import {DebugPage} from './debug-page';
import {CandidateComposer, readPendingCandidate, storePendingCandidate} from './candidate-composer';
import './style.css';
import {ReadReceipts} from './read-receipts';
import {isPreviewableImage, previewAttachment} from './attachment-preview';
import {isArchivedAgent, maxWorkspaceBudgetMiB, needsBatchReviewReconciliation, renderProjectActivity, type ActivityJob, type ActivityProject, type WorkspaceBudgetEditor} from './project-activity';
import './project-activity.css';
import {renderMessageMarkdown, mentionsOperator} from './message-markdown';
import {modelPreferencesDirty, mountModelPreferences} from './model-preferences';
import {concurrencySettingsDirty, mountConcurrencySettings} from './concurrency-settings';
import {agentPath, groupPath, routeAt, settingsPath, settingsSections, type AppRoute, type SettingsSection} from './routes';
import {approvalBusy, approvalDrafts, approvalErrors, captureChatChoiceFocus, restoreChatChoiceFocus, choiceMarkup, decisionPanelBusy, decisionQuote, decisionStateRefreshed, initDecisionPanel, mountDecisionPanel, setApprovalNote, submitApproval} from './decision-panel';
type Attachment = {id:string; name:string; media_type:string; url:string};
type MessageCommand = {kind:'backlog'|'recover_report'; project_id?:string; task_id?:string};
type Message = {forwarded_worker?:string; forward_reply_status?:'pending'|'delivered'|'unavailable'; forward_reply_reason?:string; id:string; position?:number; room_id:string; notice_detail?:'scope_request'; sender:string; recipient:string; role:string; text:string; at:string; task_id?:string; project_id?:string; attachments?:Attachment[]; reply_to?:string; operator_read_at?:string; mention_ids?:string[]; approval_id?:string; command?:MessageCommand; choice?:unknown};
type Project = ActivityProject & {status:string};
type Task = {id:string; position?:number; project_id:string; title:string; status:string; owner_id:string; waiting_on_dependencies?:boolean; waiting_on_approval?:boolean; retry_handoff_eligible?:boolean; continue_po_eligible?:boolean; resolve_hold_eligible?:boolean; retired?:boolean};
type Job = ActivityJob & {position?:number};
type Agent = {id:string; position?:number; name:string; role:string; project_id:string; status:string; model:string; model_provider?:string; model_provider_label?:string; parent_id?:string; one_shot_retired?:boolean; retired?:boolean};
type Approval = {id:string; position?:number;status:string;decision_note?:string;retired?:boolean};
type State = {messages:Message[]; projects:Project[]; tasks:Task[]; agents:Agent[]; jobs:Job[]; approvals:Approval[]};
const app = document.querySelector<HTMLDivElement>('#app')!;
const debugPage = new DebugPage();
const candidateComposer = new CandidateComposer();
let debugOpen=false;
let state:State = {messages:[],projects:[],tasks:[],agents:[],jobs:[],approvals:[]};
const workspaceBudgetEditors = new Map<string,WorkspaceBudgetEditor>();
type UpdateInfo={available:boolean;current:string;version:string;state:string;error:string};
let updateInfo:UpdateInfo|null=null;let updateBusy=false;let updateRestarting=false;
let expectedUpdate:{version:string;started:number}|null=null;let updateUnconfirmed=false;let reloadTriggered=false;let updateDeferred=false;
let observedManagedVersion='';
const updateWaitLimit=120000;
async function updateRequest(action=''):Promise<void>{
 if(updateBusy || reloadTriggered || (updateUnconfirmed && !action))return;
 if(action==='check')updateUnconfirmed=false;
 if(action==='apply'){
  const current=updateInfo?.current;const version=updateInfo?.version;
  if(current && version && current!==version){expectedUpdate={version,started:Date.now()};updateRestarting=true;updateDeferred=false;}
 }
 updateBusy=true;
 try {
  const r=await fetch('/api/update'+(action?'/'+action:''),{method:action?'POST':'GET',cache:'no-store',signal:AbortSignal.timeout(8000)});
  if(r.status===404 && !expectedUpdate){updateInfo=null;return;}
  const detail=await r.text();
  if(!r.ok){if(action==='apply'){expectedUpdate=null;updateRestarting=false;}throw new Error(detail||`Update request failed (${r.status}).`);}
  const available=r.headers.get('X-AgentChat-Update-Available')==='true';const current=r.headers.get('X-AgentChat-Update-Current')||'';const status=r.headers.get('X-AgentChat-Update-State')||'idle';
  const committed=r.headers.get('X-AgentChat-Update-Committed')==='true';
  if(status==='draining' && expectedUpdate)expectedUpdate.started=Date.now();
  if(status==='error' && expectedUpdate){expectedUpdate=null;updateRestarting=false;updateDeferred=false;}
  if(!action && available && committed && current){
   if(!observedManagedVersion)observedManagedVersion=current;
   else if(!expectedUpdate && current!==observedManagedVersion)expectedUpdate={version:current,started:Date.now()};
  }
  if(!action && expectedUpdate && available && committed && current===expectedUpdate.version){
   const health=await fetch('/api/state',{cache:'no-store',signal:AbortSignal.timeout(8000)});
   if(health.ok){
    const verify=await fetch('/api/update',{cache:'no-store',signal:AbortSignal.timeout(8000)});
    if(verify.ok && verify.headers.get('X-AgentChat-Update-Current')===expectedUpdate.version && verify.headers.get('X-AgentChat-Update-Committed')==='true'){
     if(hasUnsentWork()){updateDeferred=true;updateInfo={available:true,current,version:expectedUpdate.version,state:'deferred',error:''};return;}
     reloadTriggered=true;expectedUpdate=null;window.location.reload();return;
    }
   }
  }
  if(expireUpdate())return;
  updateInfo={available,current,version:r.headers.get('X-AgentChat-Update-Version')||'',state:status==='draining'?'draining':expectedUpdate?(updateDeferred?'deferred':'restarting'):status,error:status==='error'?detail:''};
  updateRestarting=!!expectedUpdate || status==='restarting';
 } catch(e) {
  if(expireUpdate())return;
  if(expectedUpdate || updateRestarting)updateInfo={available:true,current:updateInfo?.current||'',version:'',state:updateDeferred?'deferred':'restarting',error:''};
  else if(updateInfo)updateInfo={...updateInfo,state:'error',error:e instanceof Error?e.message:'Update unavailable.'};
 } finally {updateBusy=false;renderUpdate();}
}
function hasUnsentWork():boolean {
 if(sending || stopSending || settingsDirty || savingGuard || modelPreferencesDirty() || concurrencySettingsDirty() || commandSending || [...filesByChannel.values()].some(files=>files.length>0) || [...drafts.values()].some(text=>text.trim().length>0))return true;
 if(approvalBusy.size || decisionPanelBusy() || state.approvals.some(a=>a.status==='pending' && !a.retired && approvalDrafts.get(a.id)?.trim()))return true;
 if([...workspaceBudgetEditors.values()].some(editor=>editor.saving || editor.draft!==undefined))return true;
 try {for(let i=0;i<sessionStorage.length;i++){const key=sessionStorage.key(i);if(key && (key.startsWith('draft-text:') || key.startsWith('pending-id:') || key.startsWith('draft-reply:')) && sessionStorage.getItem(key)?.trim())return true;}}
 catch{return true;}
 return false;
}
function expireUpdate():boolean {
 if(!expectedUpdate || Date.now()-expectedUpdate.started<updateWaitLimit || (updateDeferred && hasUnsentWork()))return false;
 expectedUpdate=null;updateRestarting=false;updateDeferred=false;updateUnconfirmed=true;
 updateInfo={available:true,current:updateInfo?.current||'',version:'',state:'error',error:'Update could not be confirmed. Check the running version.'};return true;
}
function renderUpdate():void {
 const panel=app.querySelector<HTMLElement>('#update-panel');
 const unavailable=app.querySelector<HTMLElement>('#update-unavailable');
 if(!panel || !unavailable)return;
 const u=updateInfo;
 panel.hidden=!u?.available;
 unavailable.hidden=!!u?.available;
 if(!u?.available){
  unavailable.textContent=updateBusy?'Checking for updates…':'App updates are unavailable.';
  return;
 }
 const action=u.state==='available'?'download':u.state==='ready'?'apply':u.state==='idle'||u.state==='current'||u.state==='error'?'check':'';
 panel.innerHTML=`<small>${esc(u.state==='deferred'?'Update ready. Finish or clear drafts to reload.':u.state==='draining'?'Waiting for active work…':u.state==='restarting'?'Restarting…':u.state==='downloading'?'Downloading…':u.state==='checking'?'Checking…':u.state==='ready'?`Version ${u.version} is ready`:u.state==='available'?`Version ${u.version} available`:u.state==='current'?'Up to date':u.state==='error'?(u.error||'Update failed'):`Current: ${u.current}`)}</small>${action?`<button type="button" data-update-action="${action}">${action==='download'?'Download':action==='apply'?'Restart to update':'Check for updates'}</button>`:''}`;
 panel.querySelector<HTMLButtonElement>('[data-update-action]')?.addEventListener('click',()=>void updateRequest(action));
}
type WeeklyUsage={known:boolean;remaining:number|null;reset:number|null;observed:number|null;enabled:boolean;warn:number;reserve:number;paused:boolean};
let weeklyUsage:WeeklyUsage|null=null;let weeklyError='';let settingsOpen=true;let guardEnabled=false;let guardWarn='40';let guardReserve='30';let settingsDirty=false;let savingGuard=false;
let selectedSettingsSection:SettingsSection='models';
function numberHeader(r:Response,key:string):number|null {const raw=r.headers.get(key);if(raw===null || raw.trim()==='')return null;const n=Number(raw);return Number.isFinite(n)?n:null;}
async function loadWeeklyUsage(body?:URLSearchParams):Promise<void> {
 try {
  const r=await fetch(body?'/api/usage/settings':'/api/usage',{method:body?'POST':'GET',...(body?{body}:{}),cache:'no-store'});
  if(!r.ok)throw new Error(body?(await r.text()) || 'Could not save settings.':'Codex weekly allowance unavailable.');
  const remaining=numberHeader(r,'X-AgentChat-Weekly-Remaining');const warn=numberHeader(r,'X-AgentChat-Guard-Warn');const reserve=numberHeader(r,'X-AgentChat-Guard-Reserve');const enabled=r.headers.get('X-AgentChat-Guard-Enabled');
  if(warn===null || reserve===null || (enabled!=='true' && enabled!=='false'))throw new Error('Codex weekly allowance unavailable.');
  weeklyUsage={known:r.headers.get('X-AgentChat-Usage-State')==='known' && remaining!==null,remaining,reset:numberHeader(r,'X-AgentChat-Weekly-Reset'),observed:numberHeader(r,'X-AgentChat-Usage-Observed'),enabled:enabled==='true',warn,reserve,paused:r.headers.get('X-AgentChat-Guard-Paused')==='true'};weeklyError='';
  if(!settingsDirty || body){guardEnabled=weeklyUsage.enabled;guardWarn=String(warn);guardReserve=String(reserve);if(body)settingsDirty=false;}
 } catch(e) {weeklyError=e instanceof Error?e.message:'Codex weekly allowance unavailable.';if(!body)weeklyUsage=null;}
 render();
}
function weeklyLabel():string {return weeklyUsage?.known?`Codex weekly · ${weeklyUsage.remaining}% left`:'Codex weekly · unavailable';}
type SetupState='checking'|'downloading'|'ready'|'error'|'not_required';
let pendingSourceReload:'managed'|'override'|null=null;
let setupState:SetupState='checking';let setupSource='';let setupVersion='';let setupError='';let setupReady=false;let setupBlocked=false;let setupBusy=false;let setupCanRetry=false;let setupCanManaged=false;let setupCanOverride=false;let setupSwitchError='';let dataStarted=false;
function setupMarkup():string {
 const label=setupState==='checking'?'Preparing Codex…':setupState==='downloading'?'Downloading Codex…':setupState==='ready'?'Codex is ready':setupState==='not_required'?'Codex is not required in this mode':'Codex setup could not finish';
 return `<section class="setup-section" aria-label="Codex setup"><h2>Codex setup</h2><p role="status">${esc(label)}${setupVersion?` · Managed version ${esc(setupVersion)}`:''}</p>${setupSource==='override'?'<p>External CLI selected</p>':setupSource==='managed'?'<p>Managed CLI selected</p>':''}${setupSource==='override' && setupCanManaged?`<button type="button" id="setup-source" data-source="managed" ${setupBusy?'disabled':''}>Use managed CLI</button>`:setupSource==='managed' && setupCanOverride?`<button type="button" id="setup-source" data-source="override" ${setupBusy?'disabled':''}>Use external CLI</button>`:''}${setupSwitchError?`<p class="settings-error" role="alert">${esc(setupSwitchError)}</p>`:''}${setupState==='error' && setupError?`<p class="settings-error">${esc(setupError)}</p>`:''}${setupState==='error' && setupCanRetry?'<button type="button" id="setup-retry">Retry setup</button>':''}</section>`;
}
async function checkSetup(retry=false, source?:'managed'|'override'):Promise<void>{
 if(setupBusy)return;setupBusy=true;
 const priorSource=setupSource;
 const previous=[setupState,setupSource,setupVersion,setupError,setupReady,setupCanRetry,setupCanManaged,setupCanOverride].join('|');
 if(source){setupSwitchError='';render();}
 else if(retry){setupState='checking';setupCanRetry=false;render();}
 try {
  const r=await fetch(source?'/api/codex-setup/source':retry?'/api/codex-setup/retry':'/api/codex-setup',{method:source||retry?'POST':'GET',...(source?{body:new URLSearchParams({source})}:{}),cache:'no-store',signal:AbortSignal.timeout(8000)});
  if(!r.ok){if(source){setupSwitchError=r.status===409?'Cannot switch CLI while work is unsettled or the choice is unavailable.':'Could not switch CLI. Please try again.';return;}throw new Error('Waiting for the Agent Chat service.');}
  const next=r.headers.get('X-AgentChat-Codex-State');
  if(next!=='downloading' && next!=='ready' && next!=='error' && next!=='not_required')throw new Error('Waiting for the Agent Chat service.');
  setupState=next;setupSource=r.headers.get('X-AgentChat-Codex-Source')||'';setupCanManaged=r.headers.get('X-AgentChat-Codex-Can-Select-Managed')==='true';setupCanOverride=r.headers.get('X-AgentChat-Codex-Can-Select-Override')==='true';setupVersion=r.headers.get('X-AgentChat-Codex-Managed-Version')||'';
  if(source && r.status===202 && source!==priorSource && setupSource===source)pendingSourceReload=source;
  else if(pendingSourceReload && setupSource!==pendingSourceReload)pendingSourceReload=null;
  setupCanRetry=next==='error';setupError=next==='error'?(await r.text()):'';
  setupReady=next==='ready'||next==='not_required';
  if(!setupReady){setupBlocked=true;settingsOpen=true;selectedSettingsSection='codex';}
  else {
   if(!dataStarted && setupBlocked && location.pathname==='/')history.replaceState(null,'',settingsPath('codex'));
   applyLocation();
   if(!dataStarted){dataStarted=true;void refresh();void updateRequest();void loadWeeklyUsage();}
  }
 } catch {if(source)setupSwitchError='Could not confirm the CLI selection. Check setup before trying again.';else {setupState='error';setupError='Waiting for the Agent Chat service.';setupCanRetry=false;setupReady=false;setupBlocked=true;settingsOpen=true;selectedSettingsSection='codex';}}
 finally{setupBusy=false;const current=[setupState,setupSource,setupVersion,setupError,setupReady,setupCanRetry,setupCanManaged,setupCanOverride].join('|');if(source || retry || previous!==current)render();if(pendingSourceReload && setupState==='ready' && setupSource===pendingSourceReload && !hasUnsentWork() && !expectedUpdate && !updateRestarting && !updateBusy && !reloadTriggered){reloadTriggered=true;pendingSourceReload=null;window.location.reload();}}
}
function usageSettingsMarkup():string {
 const u=weeklyUsage;
 return `<h2>Codex weekly allowance</h2><p>${esc(weeklyLabel())}${u?.paused?' · Default Codex queue paused':''}</p>
  ${u?.reset?`<p class="settings-muted">Resets ${esc(new Date(u.reset*1000).toLocaleString())}</p>`:''}
  ${weeklyError?`<p role="alert" class="settings-error">${esc(weeklyError)}</p>`:''}
  ${!u?'<p class="settings-muted">Allowance settings are unavailable right now.</p>':`<form id="guard-settings">
   <label class="guard-switch"><input id="guard-enabled" type="checkbox" name="enabled" ${guardEnabled?'checked':''} ${savingGuard?'disabled':''}> Pause default Codex jobs at the weekly reserve</label>
   <label>Warn when remaining allowance is at or below <span><input id="guard-warn" name="warn" type="number" min="0" max="100" step="1" value="${esc(guardWarn)}" ${savingGuard?'disabled':''} required> %</span></label>
   <label>Pause when remaining allowance is at or below <span><input id="guard-reserve" name="reserve" type="number" min="0" max="100" step="1" value="${esc(guardReserve)}" ${savingGuard?'disabled':''} required> %</span></label>
   <p class="settings-muted">When enabled, jobs queued for the default Codex provider wait until the allowance is known and above the reserve. Eligible local jobs can still start, and running jobs can finish.</p>
   <button type="submit" ${savingGuard?'disabled':''}>${savingGuard?'Saving…':'Save settings'}</button>
  </form>`}`;
}
function settingsMarkup():string {
 let content=setupMarkup();
 if(setupReady){
  const bodies:Record<SettingsSection,string>={
   models:'<section id="model-preferences" aria-labelledby="model-preferences-title"></section>',
   providers:'<div id="local-model-provider-settings"></div>',
   usage:`${usageSettingsMarkup()}<section id="concurrency-settings" aria-labelledby="parallel-turns-title"></section>`,
   codex:content,
   updates:'<h2>App updates</h2><div id="update-panel" class="update-panel" hidden></div><p id="update-unavailable" class="settings-muted" hidden>App updates are unavailable.</p>',
  };
  const tabs=settingsSections.map(([id,label])=>{
   const selected=id===selectedSettingsSection;
   return `<a id="settings-tab-${id}" href="${settingsPath(id)}" role="tab" data-route data-settings-tab aria-controls="settings-section-${id}" aria-selected="${selected}" tabindex="${selected?0:-1}">${label}</a>`;
  }).join('');
  const panels=settingsSections.map(([id])=>`<div id="settings-section-${id}" class="settings-section" role="tabpanel" aria-labelledby="settings-tab-${id}" tabindex="0" ${id===selectedSettingsSection?'':'hidden'}>${bodies[id]}</div>`).join('');
  content=`<div class="settings-tabs" role="tablist" aria-label="Settings sections">${tabs}</div>${panels}`;
 }
 return `<section class="settings-page" aria-label="Settings" ${settingsOpen?'':'hidden'}><div class="settings-content">${content}</div></section>`;
}
function bindSettingsSections(page:HTMLElement):void {
 const list=page.querySelector<HTMLElement>('.settings-tabs');
 if(!list)return;
 const tabs=Array.from(list.querySelectorAll<HTMLAnchorElement>('[data-settings-tab]'));
 list.addEventListener('keydown',event=>{
  const index=tabs.findIndex(tab=>tab===event.target);
  if(index<0 || event.altKey || event.ctrlKey || event.metaKey)return;
  let next:number;
  switch(event.key){
   case 'ArrowLeft': next=(index+tabs.length-1)%tabs.length; break;
   case 'ArrowRight': next=(index+1)%tabs.length; break;
   case 'Home': next=0; break;
   case 'End': next=tabs.length-1; break;
   case ' ': next=index; break;
   default:return;
  }
  event.preventDefault();
  const tab=tabs[next];
  navigate(tab.pathname,tab.id);
 });
}
const workPanelKey = 'agent-chat.work-panel';
let workPanelVisible = true;
try { workPanelVisible = localStorage.getItem(workPanelKey) !== 'hidden'; } catch { /* Storage may be unavailable. */ }
const openDetails = new Set<string>();
let lastStateBody: string | undefined;
let stateCursor: string | undefined;
let stateCaughtUp = false;
let stateStale = false; let lastPoll = 0; let refreshInFlight:Promise<void>|null = null;
let recipient = 'root'; let selectedProjectId = '';
const selectionRecipientKey = 'agent-chat.selection.recipient';
const selectionProjectKey = 'agent-chat.selection.project';
let selectionReady = false;
let selectionEpoch=0;
let routePending=false;
let routeNotice='';
type ChatSelection={recipient:string;projectId:string};
const rootSelection:ChatSelection={recipient:'root',projectId:''};
function storedChat():ChatSelection {
 let savedRecipient = 'root', savedProject = '';
 try { savedRecipient=sessionStorage.getItem(selectionRecipientKey) || 'root';savedProject=sessionStorage.getItem(selectionProjectKey) || ''; } catch { /* Use the default. */ }
 const validProject=!!savedProject && state.projects.some(p=>p.id===savedProject);
 if(validProject && (savedRecipient==='group:'+savedProject || projectAgents(savedProject).some(a=>a.id===savedRecipient))){
  return {recipient:savedRecipient,projectId:savedProject};
 }
 return rootSelection;
}
function pathForChat(target:ChatSelection):string {
 if(!target.projectId)return '/root';
 if(target.recipient==='group:'+target.projectId){
  const group=state.projects.find(p=>p.id===target.projectId);
  if(group)return groupPath(group);
 }
 return agentPath(target.recipient);
}
function chatForRoute(route:AppRoute):ChatSelection|undefined {
 if(route.kind==='root')return rootSelection;
 if(route.kind==='group' && state.projects.some(p=>p.id===route.id))return {recipient:'group:'+route.id,projectId:route.id};
 if(route.kind==='agent'){
  const agent=state.agents.find(a=>a.id===route.id && !!a.project_id);
  if(agent && state.projects.some(p=>p.id===agent.project_id))return {recipient:agent.id,projectId:agent.project_id};
 }
}
function applyLocation(restoreStoredChat=false):void {
 if(!setupReady)return;
 const route=routeAt(location.pathname);
 const nextSettings=route.kind==='settings';
 const nextDebug=route.kind==='debug';
 const pending=!selectionReady && (route.kind==='legacy' || route.kind==='group' || route.kind==='agent');
 let target:ChatSelection|undefined;
 if(route.kind==='settings'){
  if(restoreStoredChat)target=storedChat();
  if(selectedSettingsSection!==route.section){
   selectedSettingsSection=route.section;
   const page=app.querySelector<HTMLElement>('.settings-page');
   if(page)page.scrollTop=0;
  }
 } else if(!pending && !nextDebug){
  target=route.kind==='legacy'?storedChat():chatForRoute(route);
  if(!target){
   target=rootSelection;
   routeNotice='This conversation link is unavailable. Open a conversation from the sidebar.';
   history.replaceState(null,'','/root');
  }else if(route.kind==='legacy'){
   history.replaceState(null,'',pathForChat(target));
  }
 }
 const chatChanged=!!target && (target.recipient!==recipient || target.projectId!==selectedProjectId);
 const contextChanged=chatChanged || nextSettings!==settingsOpen || nextDebug!==debugOpen || pending!==routePending;
 if(contextChanged){
  if(!settingsOpen && !debugOpen && !routePending && renderedRecipient===recipient){
   const scroll=app.querySelector<HTMLElement>('#chat-scroll');
   if(scroll)scrollByRecipient.set(recipient,scroll.scrollTop);
  }
  if(settingsOpen || nextDebug || pending)renderedRecipient='';
 closeMentionPicker();
  selectionEpoch++;
 }
 settingsOpen=nextSettings;
 if(debugOpen!==nextDebug)debugPage.activate(nextDebug);
 debugOpen=nextDebug;
 routePending=pending;
 if(target){
  recipient=target.recipient;
  selectedProjectId=target.projectId;
  try { sessionStorage.setItem(selectionRecipientKey,recipient);sessionStorage.setItem(selectionProjectKey,selectedProjectId); } catch { /* Storage may be unavailable. */ }
 }
 if(contextChanged)readReceipts.contextChanged();
}
function showLocation(focus?:string):void {
 routeNotice='';
 mobileNav=false;
 applyLocation();
 render();
 const target=focus?document.getElementById(focus):app.querySelector<HTMLElement>('.channel-header h1');
 target?.focus({preventScroll:true});
}
function navigate(path:string, focus?:string):void {
 if(location.pathname!==path)history.pushState(null,'',path);
 showLocation(focus);
}

type DecisionTarget = {messageId:string;roomId:string};
let highlightedDecision:DecisionTarget|undefined;
let decisionJump=0;
function decisionChat(room:string):ChatSelection|undefined {
 if(room===roomFor('root'))return rootSelection;
 const project=state.projects.find(p=>room==='group:'+p.id);
 if(project)return {recipient:room,projectId:project.id};
 const agent=state.agents.find(a=>a.id!=='root' && !!a.project_id && roomFor(a.id)===room &&
  state.projects.some(p=>p.id===a.project_id));
 return agent ? {recipient:agent.id,projectId:agent.project_id} : undefined;
}
function decisionAnchor(target:DecisionTarget):HTMLElement|undefined {
 if(settingsOpen || debugOpen || routePending || roomFor(recipient)!==target.roomId)return;
 const viewport=app.querySelector('#chat-scroll');
 return viewport?.querySelector<HTMLElement>(`[data-message-id="${CSS.escape(target.messageId)}"]`)||undefined;
}
async function jumpToDecision(target:DecisionTarget):Promise<boolean> {
 if(!target.messageId || !target.roomId)return false;
 const jump=++decisionJump, epoch=selectionEpoch, before=location.pathname;
 const matches=()=>state.messages.some(m=>m.id===target.messageId && m.room_id===target.roomId);
 if(!matches()){
  await refresh();
  if(jump!==decisionJump || epoch!==selectionEpoch || before!==location.pathname || !matches())return false;
 }
 const chat=decisionChat(target.roomId);
 if(!chat)return false;
 highlightedDecision=target;
 if(settingsOpen || debugOpen || routePending || recipient!==chat.recipient)navigate(pathForChat(chat));
 if(narrowLayout.matches && workPanelVisible)app.querySelector<HTMLButtonElement>('#work-toggle')?.click();
 const viewport=app.querySelector<HTMLElement>('#chat-scroll');
 const anchor=decisionAnchor(target);
 if(!viewport || !anchor){highlightedDecision=undefined;return false;}
 app.querySelector('.decision-jump-target')?.classList.remove('decision-jump-target');
 anchor.classList.add('decision-jump-target');
 viewport.scrollTop+=anchor.getBoundingClientRect().top-viewport.getBoundingClientRect().top;
 readReceipts.pauseForJump(viewport);
 scrollByRecipient.set(recipient,viewport.scrollTop);
 rememberScroll(viewport);
 anchor.tabIndex=-1;
 anchor.focus({preventScroll:true});
 return true;
}
const railKey='agent-chat.sidebar-collapsed';
const narrowLayout=window.matchMedia('(max-width: 760px)');
let railCollapsed=false; try {railCollapsed=localStorage.getItem(railKey)==='true';} catch {} let loading = true; let error = ''; let sending = false; let stopSending = false; let sendTarget = ''; let mobileNav = false;
type Mention = {id:string; label:string; start:number; end:number};
const mentionDrafts = new Map<string,Mention[]>();
let slashDismissed='';let slashIndex=0;
let mentionPickerTarget=''; let mentionTriggerStart=-1; let mentionQuery=''; let mentionActiveId='';
function closeMentionPicker():void {
 mentionPickerTarget='';mentionTriggerStart=-1;mentionQuery='';mentionActiveId='';
}
const caretByChannel = new Map<string,[number,number]>();
function readMentions(target:string):Mention[] {
 if(mentionDrafts.has(target))return mentionDrafts.get(target)!;
 let items:Mention[]=[];
 try { const raw=sessionStorage.getItem('draft-mentions:'+target) || '';
  if(raw)items=raw.split('|').map(part=>{const [id,start,end,label]=part.split(':');return {id:decodeURIComponent(id),label:decodeURIComponent(label),start:Number(start),end:Number(end)};})
   .filter(m=>m.id && m.label && Number.isInteger(m.start) && Number.isInteger(m.end) && m.start>=0 && m.end>m.start);
 } catch { items=[]; }
 mentionDrafts.set(target,items);return items;
}
function writeMentions(target:string,items:Mention[]):void {
 mentionDrafts.set(target,items);
 try{sessionStorage.setItem('draft-mentions:'+target,items.map(m=>[encodeURIComponent(m.id),m.start,m.end,encodeURIComponent(m.label)].join(':')).join('|'));}catch{}
}
function adjustMentions(target:string,before:string,after:string):void {
 let start=0;while(start<before.length && start<after.length && before[start]===after[start])start++;
 let oldEnd=before.length,newEnd=after.length;
 while(oldEnd>start && newEnd>start && before[oldEnd-1]===after[newEnd-1]){oldEnd--;newEnd--;}
 const delta=newEnd-oldEnd;
 writeMentions(target,readMentions(target).flatMap(m=>{
  if(oldEnd<=m.start)return [{...m,start:m.start+delta,end:m.end+delta}];
  if(start>=m.end)return [m];
  return [];
 }));
}
// Picker edits know their exact replacement range; common text in adjacent names
// must not make the general input-diff heuristic discard an untouched mention.
function adjustMentionsForRange(target:string,start:number,end:number,insertedLength:number):void {
 const delta=insertedLength-(end-start);
 writeMentions(target,readMentions(target).flatMap(m=>{
  if(m.end<=start)return [m];
  if(m.start>=end)return [{...m,start:m.start+delta,end:m.end+delta}];
  return [];
 }));
}
function mentionIds(target:string):string[] {return readMentions(target).map(m=>m.id);}
function validMentionDraft(target:string,text:string,projectId:string):boolean {
 const seen=new Set<string>();let lastEnd=0;
 for(const m of [...readMentions(target)].sort((a,b)=>a.start-b.start)) {
  if(seen.size>=32)return false;
  const agent=projectAgents(projectId).find(a=>a.id===m.id && (a.role==='po'||a.role==='worker'));
  if(!agent || agent.name!==m.label || seen.has(m.id) || m.start<lastEnd || text.slice(m.start,m.end)!=='@'+m.label)return false;
  seen.add(m.id);lastEnd=m.end;
 }
 return true;
}
function encodeIds(ids:string[]):string{return ids.map(encodeURIComponent).join('|');}
function pendingMentions(target:string):string[] | null {return decodeMentionIDs(sessionStorage.getItem('pending-mentions:'+target));}
function decodeMentionIDs(raw:string|null):string[] | null {try{if(raw===null)return null;const ids=raw?raw.split('|').map(decodeURIComponent):[];return ids.length<=32 && new Set(ids).size===ids.length && ids.every(id=>/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(id))?ids:null;}catch{return null;}}
const sameMentions=(a:string[],b:string[])=>{if(new Set(a).size!==a.length || new Set(b).size!==b.length)return false;const left=[...a].sort(),right=[...b].sort();return left.length===right.length && left.every((id,i)=>id===right[i]);};
let rootFileProject='';
const pendingFileProjectKey = (target:string) => 'pending-file-project:'+target;
function rootFileProjects():Project[] {
 return state.projects.filter(p=>p.status==='running' && state.agents.some(a=>a.id===p.po_id && a.project_id===p.id && a.role==='po' && !a.retired));
}
function rootFileProjectField():string {
 const pending=!!pendingId(recipient);
 if(recipient!=='root' || (pending ? pendingReply(recipient):draftReply(recipient)) || !draftFiles(recipient).length)return '';
 const value=pending ? sessionStorage.getItem(pendingFileProjectKey(recipient)) || '' : rootFileProject;
 const projects=rootFileProjects();
 if(!projects.length && !value)return '';
 return `<label class="root-file-project">Forward files through Root to
  <select id="root-file-project" ${pending?'disabled':''}>
   <option value="">Keep in Root chat</option>
   ${projects.map(p=>`<option value="${esc(p.id)}" ${value===p.id?'selected':''}>${esc(p.name)}</option>`).join('')}
   ${value && !projects.some(p=>p.id===value) ? `<option value="${esc(value)}" selected disabled>${esc(value)} (unavailable)</option>` : ''}
  </select>
  ${value ? '<small>32 MiB total, up to 16 images. Split larger sets into separate messages.</small>' : ''}
 </label>`;
}
const filesByChannel = new Map<string,File[]>();
const fileErrors = new Map<string,string>();
const draftFiles = (target:string) => filesByChannel.get(target) || [];
const filePreviews = new Map<File,string>();
function previewURL(file:File):string {let url=filePreviews.get(file);if(!url){url=URL.createObjectURL(file);filePreviews.set(file,url);}return url;}
function setDraftFiles(target:string,files:File[]):void {
 const previous=draftFiles(target);if(files.length)filesByChannel.set(target,files);else filesByChannel.delete(target);
 if(target==='root' && !files.length)rootFileProject='';
 for(const file of previous)if(![...filesByChannel.values()].some(items=>items.includes(file))){const url=filePreviews.get(file);if(url){URL.revokeObjectURL(url);filePreviews.delete(file);}}
}
window.addEventListener('pagehide',e=>{if(e.persisted)return;for(const url of filePreviews.values())URL.revokeObjectURL(url);filePreviews.clear();});
function draftFileCard(f:File,i:number,locked:boolean):string {
 const preview=/^image\/(png|jpeg|gif|webp)$/.test(f.type);
 return `<div class="file-card">${preview?`<img class="file-thumbnail" src="${esc(previewURL(f))}" alt="Preview of ${esc(f.name)}"><span class="file-fallback" hidden aria-hidden="true">▤</span>`:'<span class="file-fallback" aria-hidden="true">▤</span>'}<div class="file-info"><strong>${esc(f.name)}</strong><small>${f.size<1024?`${f.size} B`:`${Math.ceil(f.size/1024)} KB`}</small></div><button type="button" data-remove-file="${i}" aria-label="Remove ${esc(f.name)}" ${locked?'disabled':''}>×</button></div>`;
}

const drafts = new Map<string,string>();
function channelDraft(target:string):string { try { return drafts.get(target) ?? sessionStorage.getItem('draft-text:'+target) ?? ''; } catch { return drafts.get(target) ?? ''; } }
function storeDraft(target:string,text:string):void { drafts.set(target,text);try{sessionStorage.setItem('draft-text:'+target,text);}catch{} }
function hasEditableDraft(target:string):boolean {return drafts.has(target) || sessionStorage.getItem('draft-text:'+target)!==null;}
function clearDraft(target:string):void { drafts.delete(target);writeMentions(target,[]);try{sessionStorage.removeItem('draft-text:'+target);}catch{} }
const draft = () => channelDraft(recipient);
const pendingId = (target:string) => sessionStorage.getItem('pending-id:'+target);
const pendingText = (target:string) => sessionStorage.getItem('pending-text:'+target) || '';
const missingPendingFiles = (target:string) => !!pendingId(target) && sessionStorage.getItem('pending-files:'+target)==='yes' && !draftFiles(target).length;
let composeNotice='';
let attachmentMenuTarget='';let filePickerTarget='';
const filePicker=document.createElement('input');
filePicker.id='file-input';filePicker.type='file';filePicker.multiple=true;filePicker.hidden=true;
document.body.append(filePicker);
function addDraftFiles(target:string,incoming:FileList|File[]):void {
 if(pendingId(target)&&!missingPendingFiles(target))return;
 const files=[...draftFiles(target),...Array.from(incoming)];
 if(files.length>32 || files.some(f=>f.size>8*1024*1024) || files.reduce((n,f)=>n+f.size,0)>64*1024*1024){fileErrors.set(target,'Files were not added. Choose up to 32 files, each at most 8 MiB and 64 MiB total.');render();return;}
 fileErrors.delete(target);setDraftFiles(target,files);composeNotice='';error='';render();
}
filePicker.addEventListener('change',()=>{const target=filePickerTarget || recipient;const files=Array.from(filePicker.files || []);filePicker.value='';filePickerTarget='';if(files.length)addDraftFiles(target,files);});
filePicker.addEventListener('cancel',()=>{filePickerTarget='';});

const replyKey = (target:string) => 'draft-reply:'+target;
const pendingReply = (target:string) => sessionStorage.getItem('pending-reply:'+target) || '';
const detachedPacketPrefix = (target:string) => 'detached-packet:'+target+':';
const detachedPacketKey = (target:string,id:string) => detachedPacketPrefix(target)+id;
const detachedFiles = new Map<string,File[]>();
const detachedBusy = new Set<string>();
const packetFields = ['text','reply','mentions','files','file-project'] as const;
type PacketField = typeof packetFields[number];
function detachedField(target:string,id:string,field:PacketField):string|null {
 return sessionStorage.getItem(detachedPacketKey(target,id)+':'+field);
}
function detachedIDs(target:string):string[] {
 const prefix=detachedPacketPrefix(target);
 return Object.keys(sessionStorage).filter(key=>key.startsWith(prefix) && /^[0-9a-f-]{36}$/.test(key.slice(prefix.length))).map(key=>key.slice(prefix.length));
}
function forgetDetached(target:string,id:string):void {
 const key=detachedPacketKey(target,id);
 for(const field of packetFields)sessionStorage.removeItem(key+':'+field);
 sessionStorage.removeItem(key);
 detachedFiles.delete(key);
}
function detachPendingReply(target:string,id:string):void {
 const key=detachedPacketKey(target,id);
 for(const field of packetFields){
  const value=sessionStorage.getItem('pending-'+field+':'+target);
  if(value!==null)sessionStorage.setItem(key+':'+field,value);
 }
 sessionStorage.setItem(key,'unconfirmed');
 detachedFiles.set(key,draftFiles(target));
 const quoted=pendingReply(target);
 if(draftReply(target)===quoted)sessionStorage.removeItem(replyKey(target));
 if(!hasEditableDraft(target) && pendingText(target))storeDraft(target,pendingText(target));
 clearPendingComposer(target,id);
 setDraftFiles(target,[]);
}
function detachedPacketsMarkup(target:string):string {
 return detachedIDs(target).map(id=>{
  const key=detachedPacketKey(target,id);
  const status=sessionStorage.getItem(key);
  const busy=detachedBusy.has(key);
  const unavailable=detachedField(target,id,'files')==='yes' && !detachedFiles.get(key)?.length;
  return `<details class="notice"><summary>Earlier saved message</summary><p>${esc(detachedField(target,id,'text')||'Attachment-only message')}</p>
    <p role="status">${status==='rejected'?'The saved message was rejected. Its text is still available.':status==='conflict'?'This saved ID conflicts with another message.':unavailable?'Check delivery. The original files are unavailable after a reload.':'Delivery is unconfirmed. This saved message is separate from your draft.'}</p>
    <button type="button" data-check-detached="${esc(id)}" ${busy?'disabled':''}>Check delivery</button>
    <button type="button" data-retry-detached="${esc(id)}" ${busy||unavailable||status!=='unconfirmed'?'disabled':''}>Retry saved message</button>
  </details>`;
 }).join('');
}
function updateDetachedDelivery(target:string):boolean {
 let changed=false;
 for(const id of detachedIDs(target)){
  const key=detachedPacketKey(target,id);
  const message=state.messages.find(m=>m.id===id);
  if(!message)continue;
  const mentions=decodeMentionIDs(detachedField(target,id,'mentions'));
  const exact=message.sender==='operator' && message.room_id===roomFor(target) && message.text===(detachedField(target,id,'text')||'') &&
   (message.reply_to||'')===(detachedField(target,id,'reply')||'') &&
   (!target.startsWith('group:') || (mentions!==null && sameMentions(message.mention_ids||[],mentions)));
  if(exact){forgetDetached(target,id);changed=true;}
  else if(sessionStorage.getItem(key)!=='conflict'){sessionStorage.setItem(key,'conflict');changed=true;}
 }
 return changed;
}
async function retryDetached(target:string,id:string):Promise<void> {
 const key=detachedPacketKey(target,id);
 if(detachedBusy.has(key) || sessionStorage.getItem(key)!=='unconfirmed')return;
 detachedBusy.add(key);render();
 try{
  await refresh();
  if(stateStale || !stateCaughtUp || sessionStorage.getItem(key)!=='unconfirmed')return;
  const files=detachedFiles.get(key)||[];
  if(detachedField(target,id,'files')==='yes' && !files.length)return;
  const group=target.startsWith('group:');
  if(group && !state.projects.some(p=>'group:'+p.id===target))return;
  const mentions=group ? decodeMentionIDs(detachedField(target,id,'mentions')) : [];
  if(!mentions)return;
  const form=new FormData();
  form.set('id',id);
  form.set('text',detachedField(target,id,'text')||'');
  form.set(group?'project_id':'recipient',group?target.slice(6):target);
  const reply=detachedField(target,id,'reply'),project=detachedField(target,id,'file-project');
  if(reply)form.set('reply_to',reply);
  if(project)form.set('handoff_project',project);
  for(const mention of mentions)form.append('mention_id',mention);
  for(const file of files)form.append('files',file);
  const response=await fetch('/api/messages/upload',{method:'POST',body:form});
  if(response.ok)forgetDetached(target,id);
  else if(response.status===409)sessionStorage.setItem(key,'conflict');
  else if([400,404,413,422].includes(response.status))sessionStorage.setItem(key,'rejected');
  await refresh();
 }catch{await refresh();}
 finally{detachedBusy.delete(key);render();}
}

const draftReply = (target:string) => sessionStorage.getItem(replyKey(target)) || '';
const dismissedPendingReplyKey = (target:string) => 'dismissed-pending-reply:'+target;
function composerReply(target:string):string {
 const id=pendingId(target);
 if(!id)return draftReply(target);
 return sessionStorage.getItem(dismissedPendingReplyKey(target))===id ? '' : pendingReply(target);
}
let copyFeedback = '';
const openScopes=new Set<string>();
const scopeDetails=new Map<string,{loading:boolean;text?:string;error?:string}>();
let stopReceipt = '';
const roomFor = (target:string) => target.startsWith('group:') ? target : 'dm:'+['operator',target].sort().join(':');
const unread = (target:string) => state.messages.filter(m=>m.room_id===roomFor(target) && m.sender!=='operator' && !m.operator_read_at).length;
const unreadBadge = (target:string) => unread(target) ? `<span class="unread" aria-label="${unread(target)} unread messages">${unread(target)}</span>` : '';
const quote = (id:string, messages:Message[]) => {const m=messages.find(x=>x.id===id);return m ? `<strong>${esc(name(m.sender))}</strong><span>${esc(Array.from(messageDisplayText(m)).slice(0,160).join(''))}</span>` : decisionQuote(id) || '<span>Earlier message unavailable</span>';};
const replyQuote = (id:string, messages:Message[]) => messages.some(m=>m.id===id) ? `<button type="button" class="reply-quote" data-jump-reply="${esc(id)}" aria-label="Go to replied message">${quote(id,messages)}</button>` : `<blockquote class="reply-quote">${quote(id,messages)}</blockquote>`;
const retryReady = new Set<string>();
const conflicts = new Set<string>();
const choiceReplyNotice = 'Choose an option on the question in chat. You can add your message there as a comment.';

function clearPendingComposer(target:string,id:string):void {
 for(const key of ['pending-id:','pending-text:','pending-reply:','pending-mentions:','pending-files:','pending-file-project:','pending-candidate:','dismissed-pending-reply:'])sessionStorage.removeItem(key+target);
 retryReady.delete(target);
 conflicts.delete(target);
 if(sendScrollIntent?.id===id)sendScrollIntent=null;
}

function recoverLegacyChoiceDraft(target:string,id:string):boolean {
 if(target!=='root' || !stateCaughtUp || (sending && sendTarget===target))return false;
 const reply=pendingReply(target);
 if(!reply || sessionStorage.getItem(pendingFileProjectKey(target)))return false;
 const room=roomFor(target);
 const quoted=state.messages.find(m=>m.id===reply && m.room_id===room && m.role==='root' && m.sender==='root' && m.recipient==='operator');
 const choice=quoted?.choice as {mode?:unknown;options?:unknown;selected_ids?:unknown}|undefined;
 if(!choice || (choice.mode!=='single' && choice.mode!=='multiple') || !Array.isArray(choice.options) || choice.options.length<2)return false;
 // The server rejects chat uploads to an exact structured card. Once
 // selected, require the distinct canonical reply to be visible as well.
 const answered=Array.isArray(choice.selected_ids) && choice.selected_ids.length>0;
 const canonical=answered ? state.messages.find(m=>m.id!==id && m.reply_to===reply && m.room_id===room && m.role==='operator' && m.sender==='operator' && m.recipient==='root') : undefined;
 if(answered && !canonical)return false;
 if(!answered && choice.selected_ids!==undefined && (!Array.isArray(choice.selected_ids) || choice.selected_ids.length!==0))return false;

 const saved=pendingText(target);
 const intentionallyEdited=hasEditableDraft(target);
 const noteAlreadyRecorded=canonical?.text.endsWith('\n\nOperator note: '+saved);
 const quoteDismissed=sessionStorage.getItem(dismissedPendingReplyKey(target))===id;
 const reattach=missingPendingFiles(target);
 if(!intentionallyEdited && saved && !noteAlreadyRecorded)storeDraft(target,saved);
 if(!quoteDismissed && !draftReply(target))sessionStorage.setItem(replyKey(target),reply);
 clearPendingComposer(target,id);
 if(reattach)fileErrors.set(target,'Reattach any files you still want to send.');
 return true;
}
let renderedRecipient = ''; let scrollByRecipient = new Map<string,number>();
type ScrollAnchor = {target:string; epoch:number; width:number; height:number; bottom:boolean; id?:string; offset:number};
let resizeAnchor:ScrollAnchor | undefined;
function rememberScroll(scroll:HTMLElement):void {
 const top=scroll.getBoundingClientRect().top;
 const item=Array.from(scroll.querySelectorAll<HTMLElement>('[data-message-id]')).find(el=>el.getBoundingClientRect().bottom>top);
 resizeAnchor={target:recipient,epoch:selectionEpoch,width:window.innerWidth,height:window.innerHeight,bottom:scroll.scrollHeight-scroll.clientHeight-scroll.scrollTop<3,id:item?.dataset.messageId,offset:item ? item.getBoundingClientRect().top-top : 0};
}
function restoreResizeAnchor():void {
 const saved=resizeAnchor, scroll=app.querySelector<HTMLElement>('#chat-scroll');
 if(!saved || !scroll || saved.target!==recipient || saved.epoch!==selectionEpoch || settingsOpen || routePending)return;
 if(saved.bottom)scroll.scrollTop=scroll.scrollHeight;
 else if(saved.id){const item=Array.from(scroll.querySelectorAll<HTMLElement>('[data-message-id]')).find(el=>el.dataset.messageId===saved.id);if(item)scroll.scrollTop+=item.getBoundingClientRect().top-scroll.getBoundingClientRect().top-saved.offset;}
 scrollByRecipient.set(recipient,scroll.scrollTop);rememberScroll(scroll);
}
let sendScrollIntent:{target:string;id:string;epoch:number;confirmed:boolean}|null=null;
function confirmSendScroll(target:string,id:string):void {if(sendScrollIntent?.target===target && sendScrollIntent.id===id)sendScrollIntent.confirmed=true;}
const esc = (s:unknown) => String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]!));
function linkedApproval(m:Message):Approval|undefined {
 if(recipient!=='root' || m.room_id!==roomFor('root') || m.sender!=='root' || m.recipient!=='operator' || !m.approval_id) return undefined;
 return state.approvals.find(a=>a.id===m.approval_id);
}
function supplementalApprovalMessage(id:string,project:string):Message|undefined {
 return state.messages.find(m=>m.approval_id===id && m.project_id===project && m.room_id===roomFor('root') &&
  m.sender==='root' && m.recipient==='operator');
}
function approvalMarkup(m:Message):string {
 const choice=m.room_id===roomFor('root')?choiceMarkup(m):'';
 const approval=linkedApproval(m);
 if(!approval) return choice;
 if(approval.status==='approved' || approval.status==='denied') return `<div class="approval-status" role="status">${approval.status==='approved'?'Approved':'Denied'}${approval.decision_note?`<p>${esc(approval.decision_note)}</p>`:''}</div>`;
 if(approval.status!=='pending') return '';
 if(approval.retired) return '<div class="approval-status" role="status">Archived approval request</div>';
 const disabled=approvalBusy.has(approval.id)?'disabled':'';
 return `<div class="approval-controls" aria-label="Approval decision"><label class="approval-note">Optional note<textarea data-approval-note="${esc(approval.id)}" maxlength="4096" rows="2" ${disabled}>${esc(approvalDrafts.get(approval.id)||'')}</textarea></label><div class="approval-actions"><button type="button" data-approval="${esc(approval.id)}" data-decision="approved" ${disabled}>Approve</button><button type="button" data-approval="${esc(approval.id)}" data-decision="denied" ${disabled}>Deny</button></div>${approvalErrors.has(approval.id)?`<span role="alert">${esc(approvalErrors.get(approval.id))}</span>`:''}</div>`;
}
const taskDiagnostics = (task:Task) => {
 const taskJobs=state.jobs.filter(j=>j.task_id===task.id && j.project_id===task.project_id);
 const attempts=taskJobs.filter(j=>j.status==='uncertain' && j.diagnostic?.trim());
 const batchReviews=taskJobs.filter(needsBatchReviewReconciliation).map(j=>`<div class="task-diagnostic"><span>${esc(j.diagnostic!)}</span></div>`).join('');
 const current=attempts.filter(j=>!j.superseded).map(j=>`<div class="task-diagnostic"><span>Outcome unknown. Ask Root to check before trying again.</span><details data-diagnostic="task:${esc(j.id)}" ${openDetails.has('task:'+j.id)?'open':''}><summary>Details</summary><p>${esc(j.diagnostic!.trim())}</p></details></div>`).join('');
 const past=attempts.filter(j=>j.superseded);
 const history=past.length?`<details class="task-history" data-diagnostic="task-history:${esc(task.id)}" ${openDetails.has('task-history:'+task.id)?'open':''}><summary>Past attempts (${past.length})</summary><p>Previous effects remain unknown.</p>${past.map(j=>`<p>${esc(j.diagnostic!.trim())}</p>`).join('')}</details>`:'';
 return batchReviews+current+history;
};
const safeURL = (a:Attachment) => `/api/attachments/${encodeURIComponent(a.id)}`;
const name = (id:string) => id === 'root' ? 'Root' : state.projects.find(p=>'group:'+p.id===id)?.name ? `${state.projects.find(p=>'group:'+p.id===id)!.name} project chat` : state.agents.find(a=>a.id===id)?.name || id;
function commandPresentation(message:Message) {
 const command = message.command;
 if(!command) return;
 const project = state.projects.find(project=>project.id===command.project_id)?.name || command.project_id || '';
 switch(command.kind) {
  case 'backlog': {
   const newline = message.text.indexOf('\n');
   const brief = newline < 0 ? '' : message.text.slice(newline + 1).trim();
   return {action:'Backlog continuation requested', target:project, brief};
  }
  case 'recover_report': {
   const task = state.tasks.find(task=>task.id===command.task_id && task.project_id===command.project_id)?.title;
   return {action:'Report recovery requested', target:[project,task].filter(Boolean).join(' · '), brief:''};
  }
 }
}
function messageDisplayText(message:Message):string {
 const command = commandPresentation(message);
 return command ? [command.action,command.target,command.brief].filter(Boolean).join('\n') : message.text;
}
const project = () => state.projects.find(p=>p.id===selectedProjectId);
const inGroup = () => !!selectedProjectId && recipient==='group:'+selectedProjectId;
const archivedAgent = (agent:Agent) => isArchivedAgent(agent,state.projects.find(p=>p.id===agent.project_id));
const projectAgents = (id:string) => state.agents.filter(a=>a.project_id===id && !archivedAgent(a));
const activeProjectAgents = (id:string) => projectAgents(id).filter(agent=>!agent.one_shot_retired);
const retiredConversation = () => state.agents.some(agent=>agent.id===recipient && archivedAgent(agent));
const agentChoices = (id:string) => {
 const agents=projectAgents(id), past=agents.filter(a=>a.one_shot_retired), current=agents.filter(a=>!a.one_shot_retired);
 const archived=state.agents.filter(agent=>agent.project_id===id && archivedAgent(agent));
 const link=(a:Agent)=>`<a href="${esc(agentPath(a.id))}" class="agent-choice ${recipient===a.id?'selected':''}" data-route data-agent="${esc(a.id)}" ${!settingsOpen && recipient===a.id?'aria-current="page"':''} aria-label="Chat with ${esc(a.name)}, ${esc(memberActivity(a).label)}, ${unread(a.id)} unread"><span>${esc(a.name)}</span><span class="activity-dot ${memberActivity(a).active?'busy':''}" aria-hidden="true" title="${esc(memberActivity(a).label)}"></span>${unreadBadge(a.id)}</a>`;
 const key='past-agents:'+id, archiveKey='retired-team:'+id;
 const archivedChats=archived.length?`<details class="archived-agents" data-diagnostic="${esc(archiveKey)}" ${openDetails.has(archiveKey)?'open':''}><summary><svg class="archived-agents-chevron" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path d="M4.5 3 7.5 6 4.5 9"/></svg><span>Archived agents</span> <span class="archived-agents-count">${archived.length}</span></summary>${archived.map(link).join('')}</details>`:'';
 return current.map(link).join('')+(past.length?`<details data-diagnostic="${esc(key)}" ${openDetails.has(key)?'open':''}><summary>Past one-shot workers (${past.length}) · ${past.reduce((n,a)=>n+unread(a.id),0)} unread</summary>${past.map(link).join('')}</details>`:'')+archivedChats;
};
const projectUnread = (id:string) => unread('group:'+id)+projectAgents(id).reduce((count,a)=>count+unread(a.id),0);
const projectBadge = (id:string) => projectUnread(id) ? `<span class="unread" aria-label="${projectUnread(id)} unread messages">${projectUnread(id)}</span>` : '';
const readable = (m:Message) => m.room_id===roomFor(recipient) && m.sender!=='operator';
const date = (at:string) => {const d = new Date(at); return Number.isNaN(d.getTime()) ? '' : d.toLocaleString(undefined,{month:'short',day:'numeric',hour:'numeric',minute:'2-digit'});};
function attachment(a:Attachment) { const url=safeURL(a); return `<div class="attachment-row"><a class="attachment-download" data-download="${esc(a.id)}" href="${url}?download=1" download="${esc(a.name)}" aria-label="Download ${esc(a.name)}" title="Download"><svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path d="M12 3v11"/><path d="m8 10 4 4 4-4"/><path d="M5 17v2a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-2"/></svg></a><button type="button" class="attachment attachment-tile" data-attachment-preview="${esc(a.id)}" aria-label="Preview ${esc(a.name)}">${a.media_type?.startsWith('image/') ? `<img src="${url}" alt="" loading="lazy">` : '<span class="file-icon" aria-hidden="true">▤</span>'}<span><strong>${esc(a.name)}</strong><small>${esc(a.media_type || 'Attachment')} · Preview</small></span></button></div>`; }
function attachments(items:Attachment[]):string {
 const images=items.filter(isPreviewableImage);
 if(images.length<2)return items.map(attachment).join('');
 return `<div class="attachment-image-grid">${images.map(attachment).join('')}</div>${items.filter(a=>!isPreviewableImage(a)).map(attachment).join('')}`;
}
function memberActivity(agent:Agent):{label:string;active:boolean} {
 if(archivedAgent(agent))return {label:'Archived',active:false};
 if(loading || stateStale)return {label:'Status unavailable',active:false};
 if(agent.status==='stopped')return {label:'Stopped',active:false};
 const jobs=state.jobs.filter(j=>j.agent_id===agent.id && !(j.status==='pending' && state.tasks.some(t=>t.id===j.task_id && t.waiting_on_dependencies)));
 if(jobs.some(j=>j.status==='running'))return {label:'Working',active:true};
 if(jobs.some(j=>j.status==='submitted'))return {label:'Starting',active:false};
 if(jobs.some(j=>j.status==='pending' && !j.provider_unavailable))return {label:'Queued',active:false};
 if(jobs.some(j=>j.status==='pending'))return {label:'Provider unavailable',active:false};
 if(jobs.at(-1)?.status==='uncertain' || state.tasks.some(t=>t.owner_id===agent.id && t.status==='blocked'))return {label:'Needs attention',active:false};
 if(jobs.at(-1)?.status==='completed' && !jobs.at(-1)?.saved_scope_fulfillment && jobs.at(-1)?.diagnostic?.trim())return {label:'Failed',active:false};
 return {label:'Idle',active:false};
}
function agentActivity(target:string): {label:string; detail?:string; guidance?:string; key?:string; busy:boolean} {
 if(state.agents.some(agent=>agent.id===target && archivedAgent(agent)))return {label:'Archived',busy:false};
 if(loading) return {label:'Loading',busy:false};
 if(stateStale) return {label:'Status unavailable',busy:false};
 const groupProject=state.projects.find(p=>'group:'+p.id===target);
 const jobs=state.jobs.filter(j=>!j.retired && (groupProject
  ? j.project_id===groupProject.id && j.kind==='project_message'
  : j.agent_id===target && j.kind!=='project_message' && !(j.status==='pending' && state.tasks.some(t=>t.id===j.task_id && t.waiting_on_dependencies))));
 const newest=(status:string)=>[...jobs].reverse().find(j=>j.status===status);
 const current=newest('running') || newest('submitted') || newest('pending') || (jobs.at(-1)?.status==='uncertain' ? jobs.at(-1) : undefined);
 if(current){const reason=current.diagnostic?.trim();
  if(current.status==='pending' && current.provider_unavailable)return {label:'Provider unavailable',guidance:'Work is queued for its configured model provider.',key:current.id,busy:false};
  const label=current.status==='running'?'Working':current.status==='submitted'?(reason?'Starting · retrying':'Starting'):current.status==='pending'?(reason?'Queued · retrying':'Queued'):'Blocked · uncertain';
  const guidance=current.status==='uncertain'?'The outcome is unknown. Ask Root to check the outcome before trying again.':reason?'Waiting to retry automatically. No action needed now.':undefined;
  return {label,detail:reason,guidance,key:current.id,busy:current.status!=='uncertain'};
 }
 const last=jobs[jobs.length-1];
 if(last?.status==='completed' && !last.saved_scope_fulfillment && last.diagnostic?.trim()) {const detail=last.diagnostic.trim();const historical=last.id==='c22b9643-a9f5-441f-8fcf-fde5ebdcd903' && detail==='invalid runtime result: a new project requires an unused ID and service-owned PO';const guidance=historical?'The project was not created. Send the request again as a new message.':detail.startsWith('invalid runtime result:')?'The result was not applied. Ask Root to review what happened.':'Ask Root to review what happened before trying again.';return {label:'Failed',detail,guidance,key:last.id,busy:false};}
 return {label:'Idle',busy:false};
}
function activityMarkup(projectId:string):string {
 const editor=workspaceBudgetEditors.get(projectId);
 const budget=state.projects.find(p=>p.id===projectId)?.workspace_budget_mib || 0;
 if(editor && !editor.saving && editor.draft!==undefined && Number(editor.draft)===budget)editor.draft=undefined;
 return renderProjectActivity(state,projectId,roomFor(recipient),openDetails,id=>{const agent=state.agents.find(a=>a.id===id);return agent?memberActivity(agent):{label:'Status unavailable',active:false};},taskDiagnostics,editor);
}
function bindWorkspaceBudget(project:Project):void {
 const form=app.querySelector<HTMLFormElement>('form[data-workspace-budget]');
 const input=form?.querySelector<HTMLInputElement>('input[name="limit_mib"]');
 if(!form || !input || form.dataset.workspaceBudget!==project.id)return;
 const editor=workspaceBudgetEditors.get(project.id) || {};
 const setDraft=()=>{
  editor.draft=input.value;
  workspaceBudgetEditors.set(project.id,editor);
 };
 input.addEventListener('input',()=>{
  setDraft();
  if(Number(input.value)===(project.workspace_budget_mib || 0))editor.draft=undefined;
  editor.notice=undefined;
  editor.error=false;
  const notice=form.querySelector('.pa-budget-notice');
  if(notice)notice.textContent='';
 });
 form.addEventListener('submit',async event=>{
  event.preventDefault();
  if(editor.saving)return;
  const limit=Number(input.value);
  if(!Number.isInteger(limit) || limit<0 || limit>maxWorkspaceBudgetMiB)return;
  setDraft();
  editor.saving=true;
  editor.notice=undefined;
  editor.error=false;
  render();
  try{
   const response=await fetch(`/api/projects/${encodeURIComponent(project.id)}/workspace-budget`,{method:'POST',body:new URLSearchParams({limit_mib:String(limit)}),signal:AbortSignal.timeout(8000)});
   if(!response.ok)throw new Error('Workspace budget update failed.');
   if(refreshInFlight)await refreshInFlight;
   await refresh();
   editor.draft=undefined;
   editor.notice=limit?'Budget saved.':'Budget turned off.';
  }catch{
   editor.notice='Could not confirm the workspace budget. Check and try again.';
   editor.error=true;
  }finally{
   editor.saving=false;
   render();
  }
 });
}
function bindPanelDetails():void {
 app.querySelectorAll<HTMLDetailsElement>('details[data-diagnostic]:not(.archived-agents)').forEach(details=>{const key=details.dataset.diagnostic!;details.ontoggle=()=>{if(details.open)openDetails.add(key);else openDetails.delete(key);};});
}
const panelToggleIcon = `<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.7" aria-hidden="true"><rect x="3" y="4" width="18" height="16" rx="2"></rect><path d="M15 4v16"></path><path class="toggle-chevron" d="m9 9 3 3-3 3"></path></svg>`;
function messageActions(m:Message):string {
 return `<div class="message-actions" role="group" aria-label="Message actions"><button type="button" data-reply="${esc(m.id)}" aria-label="Reply to message from ${esc(name(m.sender))}" title="Reply" ${pendingId(recipient) || retiredConversation()?'disabled':''}><svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path d="M9 7 4 12l5 5"/><path d="M4 12h9a7 7 0 0 1 7 7"/></svg></button><button type="button" data-copy="${esc(m.id)}" aria-label="Copy message from ${esc(name(m.sender))}" title="Copy"><svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><rect x="8" y="8" width="11" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2h2"/></svg></button></div>`;
}

function renderForwarding(message:Message):string {
 if(message.forwarded_worker)return `<p class="forwarded-message-status">Forwarded question from ${esc(name(message.forwarded_worker))}</p>`;
 const reasons:Record<string,string> = {
  attachments:'Forwarded questions accept text replies. Attachments stayed in this conversation.',
  route:'The originating question or team is no longer available.',
  stopped:'The project is stopped.',
  worker:'The originating worker or appointed project owner is unavailable.',
  relay:'The project owner did not deliver this reply.',
 };
 const status=message.forward_reply_status;
 if(!status)return '';
 const text=status==='delivered'?'Reply sent to the originating worker.':status==='pending'?'Waiting for the project owner to relay this reply.':
  `Reply could not be relayed. ${reasons[message.forward_reply_reason || ''] || ''}`;
 return `<p class="forwarded-message-status">${esc(text)}</p>`;
}

function renderCommandMessage(m:Message, command:NonNullable<ReturnType<typeof commandPresentation>>, messages:Message[]):string {
 return `<article class="message command-message" data-message-id="${esc(m.id)}" aria-label="${esc(command.action)}"><div class="message-body">
  <div class="command-heading"><strong>${esc(command.action)}</strong>${command.target?`<span class="command-target">${esc(command.target)}</span>`:''}
  <span class="command-meta">Operator <time datetime="${esc(m.at)}">${esc(date(m.at))}</time></span></div>
  ${m.reply_to?replyQuote(m.reply_to,messages):''}
  ${command.brief?`<p class="message-text">${esc(command.brief)}</p>`:''}
  ${messageActions(m)}
 </div></article>`;
}

function bindRouteNavigation():void {
 app.querySelectorAll<HTMLAnchorElement>('a[data-route]').forEach(link=>link.addEventListener('click',event=>{
  if(event.defaultPrevented || event.button!==0 || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey)return;
  event.preventDefault();
  navigate(link.pathname,link.hasAttribute('data-settings-tab')?link.id:undefined);
 }));
}
function railToggleMarkup():string {
 const expanded=narrowLayout.matches ? mobileNav : !railCollapsed;
 const label=`${expanded?'Collapse':'Expand'} conversations`;
 return `<button type="button" class="rail-toggle" id="rail-toggle" aria-label="${label}" title="${label}" aria-expanded="${expanded}" aria-controls="conversation-panel">${panelToggleIcon}</button>`;
}
function bindRailNavigation():void {
 const rail=app.querySelector<HTMLButtonElement>('#rail-toggle')!;
 rail.onclick=()=>{
  const panel=app.querySelector<HTMLElement>('#conversation-panel')!;
  let expanded:boolean;
  if(narrowLayout.matches){
   mobileNav=!mobileNav;
   panel.classList.toggle('open',mobileNav);
   panel.inert=!mobileNav;
   expanded=mobileNav;
   readReceipts.contextChanged();
  }else{
   railCollapsed=!railCollapsed;
   panel.classList.toggle('rail-collapsed',railCollapsed);
   expanded=!railCollapsed;
   try{localStorage.setItem(railKey,String(railCollapsed));}catch{}
  }
  const label=`${expanded?'Collapse':'Expand'} conversations`;
  rail.setAttribute('aria-expanded',String(expanded));
  rail.setAttribute('aria-label',label);
  rail.title=label;
 };
}

function bindWorkPanelToggle(toggleFocused:boolean):void {
 const toggle = app.querySelector<HTMLButtonElement>('#work-toggle')!;
 toggle.onclick=()=>{workPanelVisible=!workPanelVisible;try{localStorage.setItem(workPanelKey,workPanelVisible?'visible':'hidden');}catch{};toggle.setAttribute('aria-expanded',String(workPanelVisible));const label=workPanelVisible?'Collapse work panel':'Expand work panel';toggle.setAttribute('aria-label',label);toggle.title=label;const panel=app.querySelector<HTMLElement>('#work-panel')!;panel.classList.toggle('collapsed',!workPanelVisible);panel.inert=!workPanelVisible;};
 if(toggleFocused) toggle.focus({preventScroll:true});
}

function syncChannelAttributes(current:Element, next:Element):void {
 for(const {name,value} of Array.from(next.attributes)){
  if(current.getAttribute(name)!==value)current.setAttribute(name,value);
 }
 for(const name of current.getAttributeNames()){
  if(!next.hasAttribute(name) && name!=='aria-describedby')current.removeAttribute(name);
 }
}

function renderChannel(markup:string):void {
 const template=document.createElement('template');
 template.innerHTML=markup;
 const path='.shell > .main > .content > .chat > .channel-header';
 const currentHeader=app.querySelector(path);
 const nextHeader=template.content.querySelector(path);
 if(!currentHeader || !nextHeader){app.replaceChildren(template.content);return;}

 // Keep the header and its ancestors connected so a background refresh does
 // not cancel a running CSS transition or disconnect the focused control.
 let current:Element=currentHeader;
 let next:Element=nextHeader;
 while(current!==app){
  syncChannelAttributes(current,next);
  const nextSiblings=Array.from(next.parentNode!.childNodes);
  const index=nextSiblings.indexOf(next);
  while(current.previousSibling)current.previousSibling.remove();
  while(current.nextSibling)current.nextSibling.remove();
  current.before(...nextSiblings.slice(0,index));
  current.after(...nextSiblings.slice(index+1));
  current=current.parentElement!;
  next=next.parentElement!;
 }
 for(const id of ['#rail-toggle','h1','#work-toggle']){
  const control=currentHeader.querySelector(id)!;
  const replacement=nextHeader.querySelector(id)!;
  syncChannelAttributes(control,replacement);
  if(id==='h1' && control.textContent!==replacement.textContent)control.textContent=replacement.textContent;
 }
}

function render() {
 // A resize can render before the native disclosure's queued toggle event.
 const choiceFocus=captureChatChoiceFocus();
 const candidateFocus=candidateComposer.focusedControl();
 const restoreDecisionFocus=document.activeElement?.classList.contains('decision-jump-target');
 const archive=app.querySelector<HTMLDetailsElement>('details.archived-agents[data-diagnostic]');
 if(archive){const key=archive.dataset.diagnostic!;if(archive.open)openDetails.add(key);else openDetails.delete(key);}
 if(attachmentMenuTarget && (attachmentMenuTarget!==recipient || settingsOpen || !setupReady))attachmentMenuTarget='';
 const attachmentOpen=attachmentMenuTarget===recipient;
 const activeAction = document.activeElement instanceof HTMLElement && app.contains(document.activeElement) ? document.activeElement : null;
 const settingsFocus=activeAction?.closest('.settings-page') ? activeAction.id : '';
 const workspaceBudgetFocus=activeAction?.closest<HTMLFormElement>('[data-workspace-budget]')?.dataset.workspaceBudget;
 const settingsScroll=app.querySelector<HTMLElement>('.settings-page:not([hidden])')?.scrollTop || 0;
 const actionFocus = activeAction ? (['reply','copy','attachmentPreview','download','scope'] as const).map(key=>({key,value:activeAction.dataset[key]})).find(x=>x.value) : undefined;
 const attachmentFocus=activeAction?.id==='upload-file'?'upload':activeAction?.id==='attach-files'?'toggle':'';
 const actionMessage = activeAction?.closest<HTMLElement>('[data-message-id]')?.dataset.messageId;
 const unmentionFocus=activeAction?.dataset.unmention;
 const oldScroll = app.querySelector<HTMLElement>('#chat-scroll');
 const oldPanelTop = app.querySelector<HTMLElement>('#work-panel-content')?.scrollTop || 0;
 const oldContentTop = app.querySelector<HTMLElement>('.content')?.scrollTop || 0;
 const same = renderedRecipient === recipient;
 const oldTop = oldScroll?.scrollTop || 0;
 const follow = !oldScroll || oldScroll.scrollHeight - oldScroll.clientHeight - oldTop < 60;
 const focused = document.activeElement?.id === 'message';
 const focusedApproval = document.activeElement instanceof HTMLTextAreaElement ? document.activeElement.dataset.approvalNote : undefined;
 const approvalSelection = focusedApproval && document.activeElement instanceof HTMLTextAreaElement ? [document.activeElement.selectionStart,document.activeElement.selectionEnd] : undefined;
 const detailsFocused = document.activeElement instanceof HTMLElement && document.activeElement.tagName === 'SUMMARY' ? document.activeElement.parentElement?.getAttribute('data-diagnostic') : null;
 const toggleFocused = document.activeElement?.id === 'work-toggle';
 const oldInput = app.querySelector<HTMLTextAreaElement>('#message');
 const selection = focused ? [oldInput?.selectionStart || 0, oldInput?.selectionEnd || 0] : null;
 const p=project(); const group=inGroup(); const msgs=routePending ? [] : state.messages.filter(m => m.room_id===roomFor(recipient)); const agents=p?activeProjectAgents(p.id):[]; const subagents=agents.filter(a=>!!a.parent_id && agents.some(parent=>parent.id===a.parent_id));
 const roomUnread = msgs.filter(m=>readable(m) && !m.operator_read_at);
 const firstUnread = roomUnread[0];
 const latestRead = msgs.filter(m=>readable(m) && !!m.operator_read_at).at(-1);
 const baseActivity=agentActivity(recipient);
 const groupRunning=!loading && !stateStale && group && p ? new Set(state.jobs.filter(j=>j.project_id===p.id && j.status==='running' && agents.some(a=>a.id===j.agent_id)).map(j=>j.agent_id)).size : 0;
 const activity=group ? (groupRunning ? {label:`${groupRunning} ${groupRunning===1?'agent':'agents'} running`,busy:true,active:true} : baseActivity.guidance ? {...baseActivity,active:false} : {label:'',busy:false,active:false}) : (()=>{const active=!loading && !stateStale && !retiredConversation() && state.jobs.some(j=>j.agent_id===recipient && j.status==='running');return {...baseActivity,label:active && baseActivity.label==='Idle'?'Working':baseActivity.label,active};})();
 const selectedMentions=group?readMentions(recipient):[];
 const mentionOpen=group && mentionPickerTarget===recipient && !pendingId(recipient);
 const mentionOptions=mentionOpen && p && selectedMentions.length<32?projectAgents(p.id).filter(a=>(a.role==='po'||a.role==='worker') && !!a.name && !/[\r\n]/.test(a.name) && !selectedMentions.some(m=>m.id===a.id) && a.name.toLocaleLowerCase().includes(mentionQuery.toLocaleLowerCase())):[];
 let mentionIndex=Math.max(0,mentionOptions.findIndex(agent=>agent.id===mentionActiveId));
 const slashCommands=recipient==='root'?[{name:'/stop',usage:'/stop <project ID>',description:'Stop project work'},{name:'/backlog',usage:'/backlog <project ID> [--snapshot]',description:'Set the scope on the next line. Use --snapshot to wait for an issue snapshot before planning.'},{name:'/backlog-staff',usage:'/backlog-staff <project ID> <snapshot UUID> <grant UUID>',description:'Confirm that the original grant permits the PO to reassign untouched snapshot work.'}]:group && p?[{name:'/workspace',usage:'/workspace <absolute-directory>',description:'Set the project workspace'},...(state.tasks.some(t=>t.project_id===p.id && t.resolve_hold_eligible)?[{name:'/resolve-hold',usage:'/resolve-hold <task UUID> <decision>',description:'Send a held-task decision privately to the project owner'}]:[]),...(state.tasks.some(t=>t.project_id===p.id && t.continue_po_eligible)?[{name:'/continue',usage:'/continue [task UUID] instruction',description:'Continue with the project owner'}]:[])]:state.agents.some(a=>a.id===recipient && a.role==='worker')?[{name:'/previews',usage:'/previews on|off',description:'Control direct image previews'}]:[];
 const slashText=channelDraft(recipient);const slashPrefix=/^\/[a-z-]*$/.test(slashText)?slashText:'';
 const slashOptions=slashPrefix && slashDismissed!==recipient+':'+slashPrefix && !pendingId(recipient)?slashCommands.filter(c=>c.name.startsWith(slashPrefix)):[];
 slashIndex=Math.max(0,Math.min(slashIndex,slashOptions.length-1));
 const tasks=state.tasks.filter(t=>!t.retired && (!p||t.project_id===p.id)).slice(-5).reverse();
 const sidebar=`<aside id="conversation-panel" class="sidebar ${mobileNav?'open':''} ${railCollapsed?'rail-collapsed':''}" aria-label="Conversations" ${narrowLayout.matches && !mobileNav?'inert':''}><div class="brand"><span class="brandmark">✳</span><div><b>Agent Chat</b><small>YOUR WORKSPACE</small></div></div><div class="conversation-navigation" ${setupReady?'':'hidden'}><div class="side-heading">CONVERSATIONS</div><a class="conversation ${!settingsOpen && !debugOpen && !routePending && recipient==='root'?'selected':''}" href="/root" data-route data-recipient="root" ${!settingsOpen && !debugOpen && !routePending && recipient==='root'?'aria-current="page"':''} aria-label="Root conversation, ${unread('root')} unread"><span class="avatar root-avatar">✳</span><span><b>Root</b><small>General conversation</small></span>${unreadBadge('root')}<span class="chevron">›</span></a><a class="conversation debug-link ${debugOpen?'selected':''}" href="/debug" data-route ${debugOpen?'aria-current="page"':''} aria-label="Debug"><span class="avatar project-avatar" aria-hidden="true">⌘</span><span><b>Debug</b></span><span class="chevron">›</span></a><div class="side-heading projects-heading">PROJECTS <span>${state.projects.length}</span></div><div class="project-list">${state.projects.length ? state.projects.map(x=>`<a class="conversation ${!debugOpen && selectedProjectId===x.id?'selected':''}" href="${esc(groupPath(x))}" data-route data-project="${esc(x.id)}" ${!settingsOpen && !debugOpen && inGroup() && !debugOpen && selectedProjectId===x.id?'aria-current="page"':''} aria-label="${esc(x.name)} project, ${projectUnread(x.id)} unread"><span class="avatar project-avatar">${esc(x.name.slice(0,1).toUpperCase())}</span><span><b>${esc(x.name)}</b><small>${esc(x.status || 'Project')}</small></span>${projectBadge(x.id)}<span class="chevron">›</span></a>${!debugOpen && selectedProjectId===x.id?`<div class="project-agents"><div class="agent-count">${activeProjectAgents(x.id).length} agents · ${activeProjectAgents(x.id).filter(a=>!!a.parent_id && activeProjectAgents(x.id).some(parent=>parent.id===a.parent_id)).length} subagents</div>${agentChoices(x.id)}</div>`:''}`).join('') : '<p class="side-empty">Projects will appear here.</p>'}</div></div><div class="sidebar-tools"><a href="/settings/usage" data-route id="weekly-control" ${setupReady?'':'hidden'} aria-label="${esc(weeklyLabel())}, open settings" aria-describedby="weekly-tooltip"><span aria-hidden="true"><svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="1.7"><circle cx="12" cy="12" r="8.5"></circle><path d="M12 3.5v8.5h8.5" stroke-linejoin="round"></path><path d="M12 3.5a8.5 8.5 0 0 1 8.5 8.5H12z" fill="currentColor" stroke="none" opacity=".45"></path></svg></span></a><a href="/settings" data-route id="open-settings" aria-label="Settings"><span aria-hidden="true"><svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round"><circle cx="12" cy="12" r="5.5"></circle><circle cx="12" cy="12" r="2"></circle><path d="M12 3.5v3M12 17.5v3M3.5 12h3M17.5 12h3M6 6l2.1 2.1m7.8 7.8L18 18M18 6l-2.1 2.1m-7.8 7.8L6 18"></path></svg></span></a></div></aside>`;
 const workToggle=`<button id="work-toggle" class="work-toggle" type="button" aria-controls="work-panel-content" aria-expanded="${workPanelVisible}" aria-label="${workPanelVisible ? 'Collapse work panel' : 'Expand work panel'}" title="${workPanelVisible ? 'Collapse work panel' : 'Expand work panel'}" ${settingsOpen || routePending?'hidden':''}>${panelToggleIcon}</button>`;
 if(debugOpen){
  renderChannel(`<div class="shell">${sidebar}<main class="main"><div class="content debug-layout">
  <section class="chat" aria-label="Debug"><header class="channel-header">${railToggleMarkup()}<h1 tabindex="-1">Debug</h1>${workToggle}</header><div id="debug-content"></div></section>
  <aside id="work-panel" class="context ${workPanelVisible ? '' : 'collapsed'}" aria-label="Work context" ${workPanelVisible ? '' : 'inert'}><div id="work-panel-content" class="context-body"></div></aside></div></main></div>`);
  debugPage.setProjects(state.projects);
  app.querySelector('#debug-content')!.append(debugPage.element);
  bindRouteNavigation();
  bindRailNavigation();
  bindWorkPanelToggle(toggleFocused);
  mountDecisionPanel(app.querySelector<HTMLElement>('#work-panel-content'));
  return;
 }
 renderChannel(`<div class="shell">${sidebar}<main class="main"><div class="content"><section class="chat" aria-label="Conversation with ${esc(group?p?.name || 'project':name(recipient))}"><header class="channel-header">${railToggleMarkup()}<h1 tabindex="-1">${settingsOpen?'Settings':routePending?'Conversation':esc(group?p?.name || 'Project':name(recipient))}</h1>${workToggle}</header>${settingsMarkup()}${routeNotice && !settingsOpen?`<p class="notice route-notice" role="status">${esc(routeNotice)}</p>` : ''}${!settingsOpen && firstUnread ? `<div class="group-unread-banner" role="status"><button type="button" id="jump-group-read" aria-label="${latestRead ? 'Jump to latest read message' : 'Jump to first unread message'}">${roomUnread.length} unread · since ${esc(date(firstUnread.at))}</button><button type="button" id="mark-group-read">Mark as read</button></div>` : ''}<div class="chat-scroll" id="chat-scroll" ${settingsOpen?'hidden':''}>${!routePending && recipient==='root' && stopReceipt?`<p class="notice" role="status">${esc(stopReceipt)}</p>`:''}${(loading || routePending) && !error?'<p class="notice" role="status">Loading conversation…</p>':''}${error?`<div class="notice error" role="alert">${esc(error)} <button id="retry">Try again</button></div>`:''}${!routePending&&!loading&&!error&&!msgs.length?'<div class="empty">No messages yet. Start the conversation below.</div>':''}<div class="messages">${msgs.map(m=>{const command=commandPresentation(m);return (m.id===firstUnread?.id ? `<div class="unread-divider" role="separator" aria-label="First unread message"><span>Unread messages</span></div>` : '') + (command ? renderCommandMessage(m,command,msgs) : m.sender==='service' && m.role==='system' && m.room_id.startsWith('group:') ? `<article class="workflow-notice" data-message-id="${esc(m.id)}" aria-label="Agent Chat workflow notice"><div><strong>Agent Chat</strong><span>${esc(date(m.at))}</span></div><p>${esc(m.text)}</p>${m.notice_detail==='scope_request'?`<button type="button" class="scope-toggle" data-scope="${esc(m.id)}" aria-expanded="${openScopes.has(m.id)}" aria-controls="scope-${esc(m.id)}">${openScopes.has(m.id)?'Hide scope request':'View scope request'}</button><div id="scope-${esc(m.id)}" class="scope-detail" ${openScopes.has(m.id)?'':'hidden'}>${scopeDetails.get(m.id)?.loading?'<span role="status">Loading scope request…</span>':scopeDetails.get(m.id)?.error?`<span role="alert">${esc(scopeDetails.get(m.id)?.error)}</span>`:`<pre>${esc(scopeDetails.get(m.id)?.text || '')}</pre>`}</div>`:''}</article>` : `<article class="message ${linkedApproval(m)?.status==='pending' ? 'pending-approval ' : ''}${group && m.sender!=='operator' && m.sender!=='service' && m.role!=='system' && ((m.mention_ids||[]).includes('operator') || mentionsOperator(m.text) || (!!m.reply_to && state.messages.some(parent=>parent.id===m.reply_to && parent.room_id===m.room_id && parent.sender==='operator')))?'operator-mention':''}" data-message-id="${esc(m.id)}"><div class="message-avatar ${m.sender==='root'?'root-avatar':''}">${esc(name(m.sender).slice(0,1).toUpperCase())}</div><div class="message-body"><div class="message-meta"><strong>${esc(name(m.sender))}</strong>${group?`<span>→ ${esc(name(m.recipient))}</span>`:''}<span>${esc(date(m.at))}</span></div>${m.reply_to?replyQuote(m.reply_to,msgs):''}${renderForwarding(m)}<div class="message-text" data-markdown-id="${esc(m.id)}">${esc(m.text)}</div>${messageActions(m)}${approvalMarkup(m)}${m.attachments?.length?`<div class="attachments">${attachments(m.attachments)}</div>`:''}</div></article>`);}).join('')}</div></div>${commandReceipts.get(recipient)?`<p class="notice command-receipt ${commandReceipts.get(recipient)?.fading?'fading':''}" role="status">${esc(commandReceipts.get(recipient)?.text)}</p>`:''}<form class="composer" id="composer" ${settingsOpen || routePending || retiredConversation()?'hidden':''} aria-busy="${(sending&&recipient===sendTarget)||(stopSending&&recipient==='root')}">${activity.label?`<div class="composer-heading"><div class="agent-activity" role="status" aria-live="polite"><span class="activity-dot ${activity.active?'busy':''}" aria-hidden="true"></span>${esc(activity.label)}</div></div>`:''}${group&&selectedMentions.length?`<div class="mention-selected" aria-label="Selected mentions">${selectedMentions.map(m=>`<button type="button" data-unmention="${esc(m.id)}" aria-label="Remove mention ${esc(m.label)}" ${pendingId(recipient)?'disabled':''}>@${esc(m.label)} ×</button>`).join('')}</div>`:''}${slashOptions.length?`<div class="mention-options" role="listbox" aria-label="Slash commands">${slashOptions.map((c,i)=>`<button type="button" role="option" aria-selected="${i===slashIndex}" data-slash-choice="${esc(c.name)}"><strong>${esc(c.usage)}</strong><small>${esc(c.description)}</small></button>`).join('')}</div>`:''}${mentionOpen?mentionOptions.length?`<div id="mention-options" class="mention-options" role="listbox" aria-label="Choose a project agent">${mentionOptions.map((a,i)=>`<button type="button" id="mention-option-${i}" role="option" tabindex="-1" aria-selected="${i===mentionIndex}" data-mention-choice="${esc(a.id)}" aria-label="Mention ${esc(a.name)}, ${esc(a.role)}, ${esc(a.id)}"><strong>${esc(a.name)}</strong><small>${esc(a.role)} · ${esc(a.id)}</small></button>`).join('')}</div>`:`<div class="mention-options" role="status"><span>${selectedMentions.length>=32?'Up to 32 agents per message.':'No matching agents.'}</span></div>`:''}${activity.guidance?`<div class="status-guidance"><span>${esc(activity.guidance)}</span>${activity.detail?`<details id="status-details" data-diagnostic="status:${esc(activity.key || '')}" ${activity.key && openDetails.has('status:'+activity.key)?'open':''}><summary id="status-details-summary">Details</summary><p>${esc(activity.detail)}</p></details>`:''}</div>`:''}${composerReply(recipient)?`<div class="compose-reply"><div><small>Replying to</small>${quote(composerReply(recipient),msgs)}</div><button type="button" id="cancel-reply" aria-label="Cancel reply" ${sending&&sendTarget===recipient?'disabled':''}>×</button></div>`:''}${detachedPacketsMarkup(recipient)}<div role="status" aria-live="polite" class="copy-feedback">${esc(copyFeedback)}</div><div class="compose-box">${fileErrors.has(recipient)?`<p class="notice" role="alert">${esc(fileErrors.get(recipient)!)}</p>`:''}${draftFiles(recipient).length?`<div class="file-list" role="region" aria-label="Attachments" tabindex="0">${draftFiles(recipient).map((f,i)=>draftFileCard(f,i,!!pendingId(recipient))).join('')}</div>`:''}${rootFileProjectField()}<div id="candidate-composer"></div><div class="compose-entry"><div class="attachment-control"><button type="button" id="attach-files" class="attach-button" aria-label="Add attachment" aria-expanded="${attachmentOpen}" aria-controls="attachment-menu" title="Add attachment" ${pendingId(recipient)&&!missingPendingFiles(recipient)?'disabled':''}>＋</button><div id="attachment-menu" class="attachment-menu" ${attachmentOpen?'':'hidden'}><button type="button" id="upload-file">Upload a file</button></div></div><span class="sr-only" id="composer-help">Press Enter to send or retry delivery. Press Shift and Enter for a new line.</span><textarea id="message" aria-describedby="composer-help" ${mentionOptions.length?`aria-autocomplete="list" aria-controls="mention-options" aria-activedescendant="mention-option-${mentionIndex}"`:''} enterkeyhint="send" rows="1" aria-label="${group?`Message ${esc(p?.name || 'project')} chat`:`Message ${esc(p?name(recipient):'Root')}`}" placeholder="${group?`Message ${esc(p?.name || 'project')} chat`:`Message ${esc(p?name(recipient):'Root')}`}" ${group&&pendingId(recipient)?'readonly':''}>${esc(group&&pendingId(recipient)?pendingText(recipient):pendingId(recipient) && !hasEditableDraft(recipient) ? pendingText(recipient) : draft())}</textarea></div><span class="sr-only" role="status" aria-live="polite">${composeNotice || (pendingId(recipient)?conflicts.has(recipient)?'The message could not be retried because its ID conflicts with another request.':retryReady.has(recipient)?'Press Enter to retry the saved message.':'Checking the saved message.':'')}</span></div></form></section><aside id="work-panel" class="context ${workPanelVisible ? '' : 'collapsed'}" aria-label="Work context" ${settingsOpen || routePending?'hidden':''} ${workPanelVisible ? '' : 'inert'}><div id="work-panel-content" class="context-body">${p?activityMarkup(p.id):`<div class="context-top"><span class="eyebrow">AT A GLANCE</span><h2>Your work</h2><p>Recent work across your workspace.</p></div><div class="context-heading"><h3>Recent work</h3><span>${tasks.length}</span></div>${tasks.length?tasks.map(t=>`<div class="task"><span class="task-dot"></span><div><strong>${esc(t.title)}</strong><small>${esc(t.status)} · ${esc(name(t.owner_id))}</small>${taskDiagnostics(t)}</div></div>`).join(''):'<p class="context-empty">No recent work to show yet.</p>'}`}</div></aside></div></main></div><div id="weekly-tooltip" class="weekly-tooltip" role="tooltip" hidden>${esc(weeklyLabel())}</div>`);
 renderUpdate();
 mountModelPreferences(app.querySelector<HTMLElement>('#model-preferences'), app.querySelector<HTMLElement>('#local-model-provider-settings'), setupReady && settingsOpen);
 mountConcurrencySettings(app.querySelector<HTMLElement>('#concurrency-settings'), setupReady && settingsOpen && selectedSettingsSection==='usage');
 const settingsPage=app.querySelector<HTMLElement>('.settings-page')!;
 bindSettingsSections(settingsPage);
 if(settingsOpen){
  settingsPage.scrollTop=settingsScroll;
  if(settingsFocus)document.getElementById(settingsFocus)?.focus({preventScroll:true});
 }
 app.querySelector<HTMLButtonElement>('#setup-retry')?.addEventListener('click',()=>void checkSetup(true));
 app.querySelector<HTMLButtonElement>('#setup-source')?.addEventListener('click',e=>void checkSetup(false,(e.currentTarget as HTMLButtonElement).dataset.source as 'managed'|'override'));
 bindRouteNavigation();
 app.querySelector<HTMLButtonElement>('#mark-group-read')?.addEventListener('click', event => { (event.currentTarget as HTMLButtonElement).disabled=true; void readReceipts.markCurrentRoomRead(); });
 app.querySelector<HTMLButtonElement>('#jump-group-read')?.addEventListener('click', () => {
  const scroll=app.querySelector<HTMLElement>('#chat-scroll');
  const target=latestRead || firstUnread;
  if (!scroll || !target) return;
  const element=Array.from(scroll.querySelectorAll<HTMLElement>('[data-message-id]')).find(el=>el.dataset.messageId===target.id);
  if (!element) return;
  scroll.scrollTop += element.getBoundingClientRect().top-scroll.getBoundingClientRect().top;
  readReceipts.pauseForJump(scroll);
  scrollByRecipient.set(recipient,scroll.scrollTop);
  rememberScroll(scroll);
 });
 app.querySelectorAll<HTMLButtonElement>('[data-jump-reply]').forEach(button=>button.addEventListener('click',()=>{
  const scroll=app.querySelector<HTMLElement>('#chat-scroll');
  const target=button.dataset.jumpReply;
  if(!scroll || !target || !msgs.some(m=>m.id===target))return;
  const element=Array.from(scroll.querySelectorAll<HTMLElement>('[data-message-id]')).find(el=>el.dataset.messageId===target);
  if(!element)return;
  scroll.scrollTop+=element.getBoundingClientRect().top-scroll.getBoundingClientRect().top;
  readReceipts.pauseForJump(scroll);
  scrollByRecipient.set(recipient,scroll.scrollTop);rememberScroll(scroll);
 }));
 const weeklyButton=app.querySelector<HTMLAnchorElement>('#weekly-control')!;
 const tooltip=app.querySelector<HTMLElement>('#weekly-tooltip')!;
 const showWeekly=()=>{const rect=weeklyButton.getBoundingClientRect();tooltip.style.left=`${Math.min(rect.right+8,window.innerWidth-180)}px`;tooltip.style.top=`${Math.max(8,rect.top)}px`;tooltip.hidden=false;};
 const hideWeekly=()=>{tooltip.hidden=true;};
 weeklyButton.addEventListener('mouseenter',showWeekly);weeklyButton.addEventListener('mouseleave',hideWeekly);weeklyButton.addEventListener('focus',showWeekly);weeklyButton.addEventListener('blur',hideWeekly);
 const guardForm=app.querySelector<HTMLFormElement>('#guard-settings');
 guardForm?.addEventListener('input',()=>{
  const form=new FormData(guardForm);
  guardEnabled=form.has('enabled');guardWarn=String(form.get('warn')||'');guardReserve=String(form.get('reserve')||'');
  settingsDirty=guardEnabled!==weeklyUsage?.enabled || guardWarn!==String(weeklyUsage?.warn) || guardReserve!==String(weeklyUsage?.reserve);
 });
 guardForm?.addEventListener('submit',e=>{e.preventDefault();if(savingGuard)return;savingGuard=true;const body=new URLSearchParams({enabled:String(guardEnabled),warn_percent:guardWarn,reserve_percent:guardReserve});void loadWeeklyUsage(body).finally(()=>{savingGuard=false;render();});render();});
 app.querySelectorAll<HTMLElement>('[data-markdown-id]').forEach(el=>{const message=msgs.find(m=>m.id===el.dataset.markdownId);if(message)renderMessageMarkdown(el,message.text,['operator','Root',...state.agents.filter(a=>!message.project_id || a.project_id===message.project_id).map(a=>a.name)]);});
 bindRailNavigation();
 bindWorkPanelToggle(toggleFocused);
 bindPanelDetails();
 if(detailsFocused)app.querySelector<HTMLDetailsElement>(`details[data-diagnostic="${CSS.escape(detailsFocused)}"]`)?.querySelector<HTMLElement>('summary')?.focus({preventScroll:true});
 if(p && !settingsOpen){
  bindWorkspaceBudget(p);
  if(workspaceBudgetFocus===p.id && activeAction?.id)document.getElementById(activeAction.id)?.focus({preventScroll:true});
 }
 app.querySelectorAll<HTMLButtonElement>('[data-attachment-preview]').forEach(b=>b.onclick=()=>{const message=msgs.find(m=>(m.attachments||[]).some(a=>a.id===b.dataset.attachmentPreview));const a=message?.attachments?.find(x=>x.id===b.dataset.attachmentPreview);if(a){previewAttachment(a,b,message?.attachments||[]);document.querySelector('dialog.attachment-preview')?.addEventListener('close',()=>readReceipts.schedule(),{once:true});readReceipts.schedule();}});
 app.querySelectorAll<HTMLButtonElement>('[data-scope]').forEach(b=>b.onclick=()=>{
  const id=b.dataset.scope!;if(openScopes.has(id)){openScopes.delete(id);render();return;}openScopes.add(id);
  if(scopeDetails.get(id)?.text!==undefined){render();return;}
  scopeDetails.set(id,{loading:true});render();
  void fetch(`/api/workflow-notices/${encodeURIComponent(id)}/scope-request`,{cache:'no-store'}).then(async response=>{
   if(!response.ok)throw new Error('Could not load the scope request.');
   scopeDetails.set(id,{loading:false,text:await response.text()});
  }).catch(()=>scopeDetails.set(id,{loading:false,error:'Could not load the scope request.'})).finally(()=>render());
 });
 app.querySelectorAll<HTMLTextAreaElement>('[data-approval-note]').forEach(input=>input.oninput=()=>{const id=input.dataset.approvalNote;if(id)setApprovalNote(id,input.value,input);});
 if(focusedApproval) { const input=Array.from(app.querySelectorAll<HTMLTextAreaElement>('[data-approval-note]')).find(el=>el.dataset.approvalNote===focusedApproval);if(input && !input.disabled){input.focus({preventScroll:true});if(approvalSelection)input.setSelectionRange(approvalSelection[0],approvalSelection[1]);} }
 app.querySelectorAll<HTMLButtonElement>('[data-approval]').forEach(b=>b.onclick=()=>{if(b.dataset.approval)submitApproval(b.dataset.approval,b.dataset.decision||'');});
 mountDecisionPanel(app.querySelector<HTMLElement>('#work-panel-content'));
 app.querySelectorAll<HTMLButtonElement>('[data-reply]').forEach(b=>b.onclick=()=>{
  const message=msgs.find(m=>m.id===b.dataset.reply);
  const target=recipient;
  if(!message || !target || pendingId(target))return;
  if(target==='root')rootFileProject='';
  sessionStorage.setItem(replyKey(target),message.id);render();app.querySelector<HTMLTextAreaElement>('#message')?.focus();
 });
 function cancelReply():void {
  const id=pendingId(recipient);
  if(id && sending && sendTarget===recipient)return;
  if(id)detachPendingReply(recipient,id);
  else sessionStorage.removeItem(replyKey(recipient));
  if(composeNotice===choiceReplyNotice)composeNotice='';
  render();focusComposerAtSaved();
 }
 app.querySelector<HTMLButtonElement>('#cancel-reply')?.addEventListener('click',cancelReply);
 app.querySelectorAll<HTMLButtonElement>('[data-check-detached]').forEach(button=>{
  button.addEventListener('click',()=>void refresh());
 });
 app.querySelectorAll<HTMLButtonElement>('[data-retry-detached]').forEach(button=>{
  const target=recipient,id=button.dataset.retryDetached!;
  button.addEventListener('click',()=>void retryDetached(target,id));
 });
 app.querySelectorAll<HTMLButtonElement>('[data-copy]').forEach(b=>b.onclick=async()=>{const m=msgs.find(x=>x.id===b.dataset.copy);if(!m)return;try{await navigator.clipboard.writeText(messageDisplayText(m));copyFeedback='';}catch{copyFeedback='Could not copy message.';}const status=app.querySelector<HTMLElement>('.copy-feedback');if(status)status.textContent=copyFeedback;});
 app.querySelector<HTMLButtonElement>('#retry')?.addEventListener('click',()=>void refresh());
 const candidateHost=app.querySelector<HTMLElement>('#candidate-composer');
 if(candidateHost)candidateComposer.mount(candidateHost,rootFileProjects(),setupReady && recipient==='root' && !settingsOpen,!!pendingId(recipient) || sending);
 if(candidateFocus?.isConnected && !candidateComposer.element.hidden)candidateFocus.focus({preventScroll:true});
 const fileProject=app.querySelector<HTMLSelectElement>('#root-file-project');
 fileProject?.addEventListener('change',()=>{rootFileProject=fileProject.value;fileErrors.delete('root');render();app.querySelector<HTMLSelectElement>('#root-file-project')?.focus();});
 const attach=app.querySelector<HTMLButtonElement>('#attach-files')!;
 const attachmentMenu=app.querySelector<HTMLElement>('#attachment-menu')!;
 attach.onclick=()=>{const open=attachmentMenu.hidden;attachmentMenuTarget=open?recipient:'';attachmentMenu.hidden=!open;attach.setAttribute('aria-expanded',String(open));if(open)app.querySelector<HTMLButtonElement>('#upload-file')?.focus();};
 app.querySelector<HTMLButtonElement>('#upload-file')!.onclick=()=>{filePickerTarget=recipient;closeAttachmentMenu();filePicker.click();};
 app.querySelectorAll<HTMLImageElement>('.file-thumbnail').forEach(img=>{img.onerror=()=>{img.hidden=true;const fallback=img.nextElementSibling as HTMLElement | null;if(fallback)fallback.hidden=false;};});
 app.querySelectorAll<HTMLButtonElement>('[data-remove-file]').forEach(b=>b.onclick=()=>{fileErrors.delete(recipient);setDraftFiles(recipient,draftFiles(recipient).filter((_,i)=>i!==Number(b.dataset.removeFile)));render();});
 const chat=app.querySelector<HTMLElement>('.chat')!;
 chat.ondragover=e=>{if(e.dataTransfer?.types.includes('Files')){e.preventDefault();chat.classList.add('dragging');}};
 chat.ondragleave=e=>{if(!chat.contains(e.relatedTarget as Node))chat.classList.remove('dragging');};
 chat.ondrop=e=>{e.preventDefault();chat.classList.remove('dragging');if(e.dataTransfer?.files)addDraftFiles(recipient,e.dataTransfer.files);};
 const input=app.querySelector<HTMLTextAreaElement>('#message')!;
 resizeComposer(input);
 const saveCaret=()=>caretByChannel.set(recipient,[input.selectionStart,input.selectionEnd]);
 const focusComposerAtSaved=()=>{const composer=app.querySelector<HTMLTextAreaElement>('#message');if(!composer)return;composer.focus();const caret=caretByChannel.get(recipient);if(caret)composer.setSelectionRange(caret[0],caret[1]);};
 const mentionList=app.querySelector<HTMLElement>('#mention-options');
 const mentionRows=mentionList ? Array.from(mentionList.querySelectorAll<HTMLButtonElement>('[data-mention-choice]')) : [];
 function revealMention():void {
  if(!mentionList)return;
  const row=mentionRows[mentionIndex].getBoundingClientRect();
  const list=mentionList.getBoundingClientRect();
  if(row.top<list.top)mentionList.scrollTop+=row.top-list.top;
  else if(row.bottom>list.bottom)mentionList.scrollTop+=row.bottom-list.bottom;
 }
 function updateMentionQuery():void {
  const fragment=input.value.slice(mentionTriggerStart,input.selectionStart);
  if(mentionTriggerStart<0 || !fragment.startsWith('@') || /[\r\n@]/.test(fragment.slice(1)) || fragment.length>81)closeMentionPicker();
  else if(fragment.slice(1)!==mentionQuery){
   mentionQuery=fragment.slice(1);mentionActiveId='';
  }
  render();
 }
 revealMention();
 input.addEventListener('select',saveCaret);input.addEventListener('click',saveCaret);input.addEventListener('keyup',saveCaret);
 input.addEventListener('compositionend',()=>{
  if(mentionPickerTarget===recipient)window.setTimeout(()=>{if(input.isConnected)updateMentionQuery();},0);
 });
 input.addEventListener('input',event=>{
  resizeComposer(input);
  const target=recipient;const before=channelDraft(target);const after=input.value;
  const previousMentions=group?readMentions(target).length:0;
  if(group)adjustMentions(target,before,after);
  storeDraft(target,after);saveCaret();
  const edit=event as InputEvent;
  if(edit.isComposing)return;
  if(group && !pendingId(target) && edit.data==='@' && input.selectionStart===input.selectionEnd){
   mentionPickerTarget=target;mentionTriggerStart=input.selectionStart-1;mentionQuery='';mentionActiveId='';
   render();return;
  }
  if(/^\/[a-z-]*$/.test(after) || /^\/[a-z-]*$/.test(before)){closeMentionPicker();slashDismissed='';slashIndex=0;render();return;}
  if(group && !pendingId(target)){
   if(mentionPickerTarget===target)updateMentionQuery();
   else if(readMentions(target).length!==previousMentions)render();
  }
 });
 input.addEventListener('keydown',e=>{
  if(e.isComposing || e.keyCode===229)return;
  if(slashOptions.length){
   if(e.key==='Escape'){e.preventDefault();slashDismissed=recipient+':'+slashPrefix;render();focusComposerAtSaved();return;}
   if(e.key==='ArrowDown'||e.key==='ArrowUp'){e.preventDefault();slashIndex=(slashIndex+(e.key==='ArrowDown'?1:-1)+slashOptions.length)%slashOptions.length;render();focusComposerAtSaved();return;}
   if((e.key==='Enter'&&!e.shiftKey)||e.key==='Tab'){e.preventDefault();chooseSlash(slashOptions[slashIndex].name);return;}
  }
  if(mentionOpen && (e.altKey || e.ctrlKey || e.metaKey))return;
  if(mentionOpen && e.key==='Escape'){e.preventDefault();closeMentionPicker();render();focusComposerAtSaved();return;}
  if(e.key==='Escape' && composerReply(recipient)){e.preventDefault();saveCaret();cancelReply();return;}
  if(mentionRows.length && !e.shiftKey && (e.key==='ArrowDown' || e.key==='ArrowUp')){
   e.preventDefault();
   mentionRows[mentionIndex].setAttribute('aria-selected','false');
   mentionIndex=(mentionIndex+(e.key==='ArrowDown'?1:-1)+mentionRows.length)%mentionRows.length;
   const row=mentionRows[mentionIndex];
   mentionActiveId=mentionOptions[mentionIndex].id;
   row.setAttribute('aria-selected','true');
   input.setAttribute('aria-activedescendant',row.id);
   revealMention();return;
  }
  if(mentionOpen && !e.shiftKey && (e.key==='Enter' || (e.key==='Tab' && mentionRows.length))){
   e.preventDefault();
   const active=mentionOptions[mentionIndex];
   if(active)chooseMention(active);
   return;
  }
  if(e.key==='Enter'&&!e.shiftKey){e.preventDefault();app.querySelector<HTMLFormElement>('#composer')!.requestSubmit();}
 });
 function chooseSlash(name:string):void {const target=recipient;const value=name+' ';storeDraft(target,value);slashDismissed='';slashIndex=0;caretByChannel.set(target,[value.length,value.length]);render();focusComposerAtSaved();}
 app.querySelectorAll<HTMLButtonElement>('[data-slash-choice]').forEach(button=>button.addEventListener('click',()=>chooseSlash(button.dataset.slashChoice!)));
 function chooseMention(agent:Agent):void {
  if(pendingId(recipient))return;
  const target=recipient;
  const before=channelDraft(target);const [start,end]=[mentionTriggerStart,input.selectionEnd];
  if(start<0 || input.selectionStart!==end || before.slice(start,end)!=='@'+mentionQuery){
   closeMentionPicker();render();focusComposerAtSaved();return;
  }
  const token='@'+agent.name;const after=before.slice(0,start)+token+' '+before.slice(end);
  adjustMentionsForRange(target,start,end,token.length+1);storeDraft(target,after);
  writeMentions(target,[...readMentions(target),{id:agent.id,label:agent.name,start,end:start+token.length}]);
  const pos=start+token.length+1;caretByChannel.set(target,[pos,pos]);closeMentionPicker();render();focusComposerAtSaved();
 }
 mentionRows.forEach((row,i)=>{
  row.addEventListener('mousedown',event=>event.preventDefault());
  row.onclick=()=>chooseMention(mentionOptions[i]);
 });
 app.querySelectorAll<HTMLButtonElement>('[data-unmention]').forEach(button=>button.addEventListener('click',()=>{
  if(!group || pendingId(recipient))return;
  const target=recipient;const mention=readMentions(target).find(m=>m.id===button.dataset.unmention);if(!mention)return;
  const before=channelDraft(target);const end=before[mention.end]===' '?mention.end+1:mention.end;
  const after=before.slice(0,mention.start)+before.slice(end);adjustMentionsForRange(target,mention.start,end,0);storeDraft(target,after);
  caretByChannel.set(target,[mention.start,mention.start]);render();const composer=app.querySelector<HTMLTextAreaElement>('#message');composer?.focus();composer?.setSelectionRange(mention.start,mention.start);
 }));
 if(unmentionFocus)Array.from(app.querySelectorAll<HTMLButtonElement>('[data-unmention]')).find(b=>b.dataset.unmention===unmentionFocus)?.focus({preventScroll:true});
 const newScroll=app.querySelector<HTMLElement>('#chat-scroll')!;
 const intent=sendScrollIntent;
 if(intent && (intent.epoch!==selectionEpoch || intent.target!==recipient || settingsOpen))sendScrollIntent=null;
 const scrollToSent=!!sendScrollIntent?.confirmed && msgs.some(m=>m.id===sendScrollIntent?.id);
 newScroll.scrollTop=scrollToSent ? newScroll.scrollHeight : same ? (follow ? newScroll.scrollHeight : oldTop) : (scrollByRecipient.get(recipient) ?? newScroll.scrollHeight);
 if (!scrollToSent && !same && !scrollByRecipient.has(recipient) && firstUnread) {
  const divider = newScroll.querySelector<HTMLElement>('.unread-divider');
  if (divider) newScroll.scrollTop += divider.getBoundingClientRect().top - newScroll.getBoundingClientRect().top;
 }
 if(scrollToSent){scrollByRecipient.set(recipient,newScroll.scrollTop);sendScrollIntent=null;rememberScroll(newScroll);}
 if(!routePending && (!resizeAnchor || resizeAnchor.target!==recipient || (resizeAnchor.width===window.innerWidth && resizeAnchor.height===window.innerHeight)))rememberScroll(newScroll);
 app.querySelector<HTMLElement>('.content')!.scrollTop=same ? oldContentTop : 0;
 app.querySelector<HTMLElement>('#work-panel-content')!.scrollTop=same ? oldPanelTop : 0;
 renderedRecipient=routePending?'':recipient;
 if(selection){input.focus({preventScroll:true});input.setSelectionRange(selection[0],selection[1]);}
 else if(same && attachmentFocus && (attachmentFocus==='toggle' || attachmentOpen))app.querySelector<HTMLButtonElement>(attachmentFocus==='upload'?'#upload-file':'#attach-files')?.focus({preventScroll:true});
 else if(same && actionFocus) {const replacement=Array.from(app.querySelectorAll<HTMLElement>('[data-reply],[data-copy],[data-attachment-preview],[data-download],[data-scope]')).find(el=>el.dataset[actionFocus.key]===actionFocus.value && el.closest<HTMLElement>('[data-message-id]')?.dataset.messageId===actionMessage);replacement?.focus({preventScroll:true});}
 app.querySelector<HTMLFormElement>('#composer')!.onsubmit=e=>{e.preventDefault();void send();};
 if(highlightedDecision){
  const anchor=decisionAnchor(highlightedDecision);
  anchor?.classList.add('decision-jump-target');
  if(anchor && restoreDecisionFocus){anchor.tabIndex=-1;anchor.focus({preventScroll:true});}
 }
 if(same)restoreChatChoiceFocus(choiceFocus);
 readReceipts.schedule();
}
type StatePage = Partial<State> & {
 cursor?: string;
 more?: boolean;
 removed?: Partial<Record<'message'|'project'|'task'|'agent'|'job'|'approval', string[]>>;
};

function stateRows<T extends {id:string; position?:number}>(current:T[], updates:T[] = [], removed:string[] = []):T[] {
 if(!updates.length && !removed.length)return current;
 const merged = new Map(current.map(row => [row.id, row]));
 for(const id of removed)merged.delete(id);
 for(const row of updates)merged.set(row.id, row);
 return [...merged.values()].sort((a,b) => a.position !== undefined && b.position !== undefined
  ? a.position - b.position
  : a.id.localeCompare(b.id));
}

function applyStatePage(page:StatePage):boolean {
 const removed = page.removed || {};
 const next:State = {
  messages: stateRows(state.messages, page.messages || [], removed.message),
  projects: stateRows(state.projects, page.projects || [], removed.project),
  tasks: stateRows(state.tasks, page.tasks || [], removed.task),
  agents: stateRows(state.agents, page.agents || [], removed.agent),
  jobs: stateRows(state.jobs, page.jobs || [], removed.job),
  approvals: stateRows(state.approvals, page.approvals || [], removed.approval),
 };
 const changed = next.messages !== state.messages || next.projects !== state.projects ||
  next.tasks !== state.tasks || next.agents !== state.agents || next.jobs !== state.jobs || next.approvals !== state.approvals;
 if(changed)state = next;
 return changed;
}

async function fetchState():Promise<boolean> {
 let changed = false;
 stateCaughtUp = false;
 for(let remaining = 4; stateCursor && remaining > 0; remaining--){
  const r = await fetch('/api/state/changes?after='+encodeURIComponent(stateCursor), {cache:'no-store',signal:AbortSignal.timeout(8000)});
  if(r.status === 409){
   stateCursor = undefined;
   lastStateBody = undefined;
   break;
  }
  if(!r.ok)throw new Error(`Could not load conversations (${r.status}).`);
  const page = await r.json() as StatePage;
  if(!page.cursor)throw new Error('The conversation update did not include a cursor.');
  changed = applyStatePage(page) || changed;
  stateCursor = page.cursor;
  if(!page.more){
   stateCaughtUp = true;
   return changed;
  }
 }
 if(stateCursor)return changed;

 const r = await fetch('/api/state', {cache:'no-store',signal:AbortSignal.timeout(8000)});
 if(!r.ok)throw new Error(`Could not load conversations (${r.status}).`);
 const body = await r.clone().text();
 if(body !== lastStateBody){
  const data = await r.json() as StatePage;
  state = {messages:data.messages||[],projects:data.projects||[],tasks:data.tasks||[],agents:data.agents||[],jobs:data.jobs||[],approvals:data.approvals||[]};
  stateCursor = data.cursor;
  lastStateBody = stateCursor ? undefined : body;
  changed = true;
 }
 stateCaughtUp = true;
 return changed;
}

function refresh():Promise<void> {
 if(refreshInFlight)return refreshInFlight;
 lastPoll=Date.now();
 refreshInFlight=(async()=>{
  let needsRender=loading || stateStale || !!error;
  let initialSelection=false;
  try {
   needsRender = await fetchState() || needsRender;
   if(stateCaughtUp){
    initialSelection=!selectionReady;
    selectionReady=true;
    const route=routeAt(location.pathname);
    if(initialSelection || (needsRender && (route.kind==='group' || route.kind==='agent') && !chatForRoute(route))){
     applyLocation(initialSelection);
     needsRender=true;
    }
   }
   for(const target of ['root',...state.agents.map(a=>a.id),...state.projects.map(p=>'group:'+p.id)]) {
    const id=pendingId(target);
    if(id && target.startsWith('group:') && pendingMentions(target)===null){if(retryReady.delete(target))needsRender=true;continue;}
    const pendingCandidate=id && target==='root' ? readPendingCandidate(target) : undefined;
    const proposal=id && pendingCandidate?.approval_before_start ? supplementalApprovalMessage(id,pendingCandidate.project_id) : undefined;
    if(id && proposal){
     if(channelDraft(target).trim()===pendingText(target))clearDraft(target);
     candidateComposer.reset();
     clearPendingComposer(target,id);
     if(state.approvals.some(a=>a.id===id && a.status==='pending'))setCommandReceipt(target,'Awaiting your approval in Root.',true);
     needsRender=true;
    } else if(id && state.messages.some(m=>m.id===id && m.sender==='operator' && m.room_id===roomFor(target) && m.text===pendingText(target) && (m.reply_to||'')===pendingReply(target) && (!target.startsWith('group:') || (pendingMentions(target)!==null && sameMentions(m.mention_ids||[],pendingMentions(target)!))))){
     confirmSendScroll(target,id);retryReady.delete(target);if(channelDraft(target).trim()===pendingText(target)) clearDraft(target);
     if(readPendingCandidate(target))candidateComposer.reset();
     storePendingCandidate(target);
     sessionStorage.removeItem('pending-id:'+target);sessionStorage.removeItem('pending-text:'+target);sessionStorage.removeItem('pending-files:'+target);sessionStorage.removeItem(pendingFileProjectKey(target));setDraftFiles(target,[]);
     if(draftReply(target)===pendingReply(target))sessionStorage.removeItem(replyKey(target));
     sessionStorage.removeItem('pending-reply:'+target);sessionStorage.removeItem('pending-mentions:'+target);sessionStorage.removeItem(dismissedPendingReplyKey(target));needsRender=true;
    } else if(id && state.messages.some(m=>m.id===id)){
     if(!conflicts.has(target) || retryReady.has(target))needsRender=true;
     conflicts.add(target);retryReady.delete(target);
    } else if(id && recoverLegacyChoiceDraft(target,id)){
     if(target===recipient)composeNotice='Your chat message was not sent. Your draft is still here.';
     needsRender=true;
    } else if(id && pendingReply(target) && sessionStorage.getItem(dismissedPendingReplyKey(target))===id && (!sending || sendTarget!==target)){
     detachPendingReply(target,id);
     needsRender=true;
    } else if(id && stateCaughtUp && !conflicts.has(target)){
     if(!retryReady.has(target))needsRender=true;
     retryReady.add(target);
    }
    needsRender=updateDetachedDelivery(target) || needsRender;
   }
   stateStale=false;error='';
  } catch(e){
   const nextError=e instanceof Error?e.message:'Could not load conversations.';
   if(!stateStale || error!==nextError)needsRender=true;
   stateStale=true;error=nextError;
  } finally {
   loading=false;
   if(needsRender && (!settingsOpen || initialSelection))render();
   decisionStateRefreshed(!stateStale);
  }
 })();
 return refreshInFlight.finally(()=>{refreshInFlight=null;});
}
initDecisionPanel({messages:()=>state.messages,activeRoom:()=>selectionReady && !settingsOpen && !debugOpen && !routePending ? roomFor(recipient) : '',approvals:()=>state.approvals,projectName:id=>state.projects.find(p=>p.id===id)?.name||'',jumpToDecision,refreshState:async()=>{if(refreshInFlight)await refreshInFlight;await refresh();},rerender:()=>render()});
let commandSending=false;
type CommandReceipt={text:string; fading:boolean; timer?:number};
const commandReceipts=new Map<string,CommandReceipt>();
function clearCommandReceipt(target:string):void {const previous=commandReceipts.get(target);if(previous?.timer)window.clearInterval(previous.timer);commandReceipts.delete(target);}
function setCommandReceipt(target:string,text:string,success=false):void {
 clearCommandReceipt(target);const receipt:CommandReceipt={text,fading:false};commandReceipts.set(target,receipt);
 if(success){let visibleMs=0,last=Date.now();receipt.timer=window.setInterval(()=>{const now=Date.now();if(recipient===target && !settingsOpen && !debugOpen && !document.hidden)visibleMs+=now-last;last=now;if(visibleMs<5000)return;window.clearInterval(receipt.timer);receipt.fading=true;if(recipient===target)render();window.setTimeout(()=>{if(commandReceipts.get(target)!==receipt)return;clearCommandReceipt(target);if(recipient===target)render();},250);},100);}
 if(recipient===target)render();
}
async function workspaceCommand(target:string, projectId:string, text:string):Promise<void>{
 const report=(message:string,success=false)=>setCommandReceipt(target,message,success);
 if(commandSending || sending || stopSending)return;
 const path=text.slice('/workspace'.length).trim();
 if(!path || draftFiles(target).length || draftReply(target)){report('Use /workspace <absolute-directory>, without attachments or a reply.');return;}
 commandSending=true;clearCommandReceipt(target);if(recipient===target)render();
 try {const response=await fetch(`/api/projects/${encodeURIComponent(projectId)}/workspace`,{method:'POST',body:new URLSearchParams({path})});
  if(response.ok){if(channelDraft(target).trim()===text)clearDraft(target);report('Project workspace updated.',true);await refresh();}
  else {const detail=response.status===400?'Enter an absolute path to an existing directory.':response.status===404?'Project was not found.':response.status===409?'Cannot change workspace while project work is pending or active.':`Could not update the workspace (HTTP ${response.status}).`;report(`${detail} The command remains in your draft.`);}
 } catch {report('Could not confirm the workspace update. The command remains in your draft.');}
 finally {commandSending=false;if(recipient===target)render();}
}
async function previewsCommand(target:string,text:string):Promise<void>{
 if(commandSending || sending || stopSending)return;
 const value=text.slice('/previews'.length).trim();
 if((value!=='on' && value!=='off') || draftFiles(target).length || draftReply(target)) {setCommandReceipt(target,'Use /previews on or /previews off without attachments or a reply.');return;}
 commandSending=true;clearCommandReceipt(target);if(recipient===target)render();
 try {
  const response=await fetch(`/api/agents/${encodeURIComponent(target)}/operator-previews`,{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded'},body:new URLSearchParams({enabled:value==='on'?'true':'false'})});
  if(!response.ok) throw new Error('preference failed');
  if(channelDraft(target).trim()===text)clearDraft(target);
  setCommandReceipt(target,value==='on'?'Direct image previews enabled.':'Direct image previews disabled.',true);
 } catch {setCommandReceipt(target,'Could not change direct image previews. The command remains in your draft.');}
 finally {commandSending=false;if(recipient===target)render();}
}
async function resolveHoldCommand(target:string, projectId:string, text:string):Promise<void>{
 const report=(message:string,success=false)=>setCommandReceipt(target,message,success);
 if(commandSending || sending || stopSending)return;
 const match=/^\/resolve-hold\s+([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\s+([\s\S]+)$/i.exec(text);
 if(!match || !match[2].trim() || new TextEncoder().encode(match[2].trim()).length>4096 || draftFiles(target).length || draftReply(target)){report('Use /resolve-hold <full task UUID> <decision>, without attachments or a reply (maximum 4 KiB).');return;}
 const note=match[2].trim(),key='hold-command:'+target, prior=sessionStorage.getItem(key+':id');
 if(!prior && (stateStale || !state.tasks.some(t=>t.id===match[1] && t.project_id===projectId && t.resolve_hold_eligible))){report('This exact held task is not currently available. The command remains in your draft.');return;}
 if(prior && (sessionStorage.getItem(key+':task')!==match[1] || sessionStorage.getItem(key+':note')!==note)){report('A prior decision may already be queued. Check its status before changing it.');return;}
 const id=prior||crypto.randomUUID();sessionStorage.setItem(key+':id',id);sessionStorage.setItem(key+':task',match[1]);sessionStorage.setItem(key+':note',note);
 commandSending=true;clearCommandReceipt(target);if(recipient===target)render();
 try {const response=await fetch(`/api/tasks/${encodeURIComponent(match[1])}/resolve-hold`,{method:'POST',body:new URLSearchParams({id,project:projectId,note})});
  if(response.status===202){if(channelDraft(target).trim()===text)clearDraft(target);sessionStorage.removeItem(key+':id');sessionStorage.removeItem(key+':task');sessionStorage.removeItem(key+':note');report('Hold decision queued privately for the project owner.',true);await refresh();}
  else if(response.status===409){report('The held task is no longer available. The command remains in your draft.');await refresh();}
  else report(`Could not confirm the decision (HTTP ${response.status}). The command remains in your draft.`);
 }catch{report('Could not confirm the decision. The command remains in your draft; press Enter to retry.');}
 finally{commandSending=false;if(recipient===target)render();}
}
async function projectCommand(target:string, projectId:string, text:string):Promise<void>{
 const report=(message:string,success=false)=>setCommandReceipt(target,message,success);
 if(commandSending || sending || stopSending)return;
 if(/^\/retry-handoff(?:\s|$)/.test(text)){report('This legacy handoff command is retired. Continue through the current project owner.');return;}
 const rest=text.slice(9).trim();
 const uuid=/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
 const first=rest.split(/\s+/,1)[0]||'';const explicit=uuid.test(first)?first:'';
 const note=(explicit?rest.slice(first.length):rest).trim();
 if(draftFiles(target).length || draftReply(target) || !note || new TextEncoder().encode(note).length>4096){report('Use /continue [task UUID] instruction, without attachments or a reply (maximum 4 KiB).');return;}
 if(stateStale){report('Task status is unavailable. Refresh before trying this command.');return;}
 const key='po-command:'+target;
 const oldId=sessionStorage.getItem(key+':id');
 const oldTask=sessionStorage.getItem(key+':task');
 const oldNote=sessionStorage.getItem(key+':note');
 const priorTask=oldId && uuid.test(oldId) && oldNote===note && (!explicit || explicit===oldTask)
   ? state.tasks.find(t=>t.project_id===projectId && t.id===oldTask) : undefined;
 if(oldId && !priorTask){report('A previous request may already have been accepted. Retry its original instruction.');return;}
 const eligible=state.tasks.filter(t=>t.project_id===projectId && t.continue_po_eligible);
 const task=priorTask??(explicit?eligible.find(t=>t.id===explicit):eligible.length===1?eligible[0]:undefined);
 if(!task){report(eligible.length>1 && !explicit?`Multiple eligible tasks. Add the full task UUID: ${eligible.map(t=>`${t.title} (${t.id})`).join('; ')}`:'No matching eligible task. The command remains in your draft.');return;}
 const requestId=oldId||crypto.randomUUID();
 sessionStorage.setItem(key+':id',requestId);
 sessionStorage.setItem(key+':task',task.id);
 sessionStorage.setItem(key+':note',note);
 const clearRetry=()=>{
   if(sessionStorage.getItem(key+':id')!==requestId || sessionStorage.getItem(key+':task')!==task.id || sessionStorage.getItem(key+':note')!==note)return;
   sessionStorage.removeItem(key+':id');
   sessionStorage.removeItem(key+':task');
   sessionStorage.removeItem(key+':note');
 };
 commandSending=true;clearCommandReceipt(target);if(recipient===target)render();
 try{const response=await fetch(`/api/tasks/${encodeURIComponent(task.id)}/continue-po`,{method:'POST',body:new URLSearchParams({id:requestId,note})});
  if(response.status===202){
    if(channelDraft(target).trim()===text)clearDraft(target);
    clearRetry();
    const restored=response.headers.get('X-Agent-Chat-Continuation')==='saved-backlog-restored';
    report(restored?'Saved backlog scheduling restored.':'PO continuation queued.',true);
    await refresh();
  }
  else if(response.status===409){clearRetry();report('This task is no longer eligible. The command remains in your draft.');await refresh();}
  else report(`Could not confirm the request (HTTP ${response.status}). The command remains in your draft.`);
 }catch{report('Could not confirm the request. The command remains in your draft; press Enter to retry.');}
 finally{commandSending=false;if(recipient===target)render();}
}
async function stopFromComposer(text:string):Promise<void> {
 clearCommandReceipt('root');
 const match=/^\/stop ([a-z0-9][a-z0-9-]{0,62})$/.exec(text);
 if(!match || draftFiles('root').length || draftReply('root')){stopReceipt='Use /stop followed by an exact project ID, without attachments or a reply.';render();return;}
 const id=match[1];
 if(!state.projects.some(p=>p.id===id)){stopReceipt=`Project ${id} was not found. The command remains in your draft.`;render();return;}
 stopSending=true;stopReceipt='';render();
 try {
  const response=await fetch(`/api/projects/${encodeURIComponent(id)}/stop`,{method:'POST'});
  if(!response.ok)throw new Error('Stop request failed');
  if(channelDraft('root').trim()===text)clearDraft('root');
  if(refreshInFlight)await refreshInFlight;await refresh();
  if(stateStale)stopReceipt=`Stop requested for ${id}. The current outcome is unavailable.`;
  else {const count=state.jobs.filter(j=>j.project_id===id && ['submitted','running','uncertain'].includes(j.status)).length;setCommandReceipt('root',`Stop requested for ${id}. ${count} ${count===1?'job remains':'jobs remain'} submitted, running or uncertain.`,true);}
 } catch {stopReceipt=`Could not confirm the stop request for ${id}. The command remains in your draft.`;}
 finally {stopSending=false;render();}
}
async function send(){if(!setupReady || retiredConversation())return;const target=recipient;const command=draft().trim();const priorCandidate=pendingId(target) ? readPendingCandidate(target) : undefined;
 const candidate=target==='root' ? (pendingId(target) ? priorCandidate : candidateComposer.value()) : undefined;
 if(typeof candidate==='string'){composeNotice=candidate;render();return;}
 if(candidate && (draftFiles(target).length || (pendingId(target)?pendingReply(target):draftReply(target)) || (!pendingId(target) && (!command || command.startsWith('/'))))){
  composeNotice='Enter a standalone candidate brief without a command, reply or file upload.';render();return;
 }
 if(target==='root' && !pendingId(target) && /^\/stop(?:\s|$)/.test(command)){if(!stopSending)await stopFromComposer(command);return;}if(!pendingId(target) && state.agents.some(a=>a.id===target && a.role==='worker') && /^\/previews(?:\s|$)/.test(command)){await previewsCommand(target,command);return;}const groupProject=state.projects.find(p=>'group:'+p.id===target);if(target.startsWith('group:')&&!groupProject)return;if(groupProject && !pendingId(target) && /^\/resolve-hold(?:\s|$)/.test(command)){await resolveHoldCommand(target,groupProject.id,command);return;}if(groupProject && !pendingId(target) && /^\/workspace(?:\s|$)/.test(command)){await workspaceCommand(target,groupProject.id,command);return;}if(groupProject && !pendingId(target) && /^\/(?:continue|retry-handoff)(?:\s|$)/.test(command)){await projectCommand(target,groupProject.id,command);return;}const prior=pendingId(target);if(prior && pendingReply(target) && (!composerReply(target) || (hasEditableDraft(target) && draft().trim()!==pendingText(target)))){composeNotice='Cancel the earlier reply to save it separately and send this draft.';render();return;}const text=prior ? pendingText(target) : draft().trim();if(!prior && text && detachedIDs(target).some(saved=>sessionStorage.getItem(detachedPacketKey(target,saved))!=='rejected' && detachedField(target,saved,'text')===text && (!draftReply(target) || detachedField(target,saved,'reply')===draftReply(target)))){composeNotice='This text matches an earlier unconfirmed message. Check the saved message, or change this draft before sending.';render();return;}if((!text && !draftFiles(target).length && !prior)||sending||stopSending)return;if(prior&&!retryReady.has(target)){await refresh();if(!retryReady.has(target))return;}const files=draftFiles(target);if(prior && missingPendingFiles(target)){composeNotice='Reattach the files before retrying the saved message.';render();app.querySelector<HTMLButtonElement>('#attach-files')?.focus();return;}const id=prior || crypto.randomUUID();const reply=prior ? pendingReply(target) : draftReply(target);const fileProject=target==='root' && files.length && !reply ? (prior ? sessionStorage.getItem(pendingFileProjectKey(target)) || '' : rootFileProject) : '';if(fileProject && !prior && !rootFileProjects().some(p=>p.id===fileProject)){composeNotice='Choose an available project before sending files to its owner.';render();return;}const savedMentions=prior && groupProject ? pendingMentions(target) : [];if(prior && groupProject && savedMentions===null){error='Saved mention targets are unavailable. Check the outcome before retrying.';render();return;}const mentions=prior ? savedMentions! : groupProject ? mentionIds(target) : [];if(groupProject && !prior && !validMentionDraft(target,channelDraft(target),groupProject.id)){error='A selected mention is no longer valid. Remove it and choose the agent again.';render();return;}sendScrollIntent={target,id,epoch:selectionEpoch,confirmed:false};retryReady.delete(target);sessionStorage.setItem('pending-id:'+target,id);sessionStorage.setItem('pending-text:'+target,text);sessionStorage.setItem('pending-reply:'+target,reply);if(!prior){storePendingCandidate(target,candidate);sessionStorage.setItem('pending-mentions:'+target,encodeIds(mentions));sessionStorage.setItem('pending-files:'+target,files.length?'yes':'no');if(fileProject)sessionStorage.setItem(pendingFileProjectKey(target),fileProject);else sessionStorage.removeItem(pendingFileProjectKey(target));}closeMentionPicker();composeNotice='';sending=true;sendTarget=target;render();try{const form=new FormData();form.set('id',id);form.set('text',text);form.set(groupProject?'project_id':'recipient',groupProject?groupProject.id:target);if(reply)form.set('reply_to',reply);if(fileProject)form.set('handoff_project',fileProject);for(const mention of mentions)form.append('mention_id',mention);for(const file of files)form.append('files',file);let r:Response;
 if(candidate){
  const {approval_before_start,...scope}=candidate;
  const path=approval_before_start ? `/api/projects/${encodeURIComponent(scope.project_id)}/supplemental-intake-proposals` : '/api/messages';
  const packet=approval_before_start ? {id,text,local_candidate:scope} : {id,recipient:target,text,local_candidate:scope};
  r=await fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(packet)});
 }else{
  r=await fetch('/api/messages/upload',{method:'POST',body:form});
 }
 if(candidate && (r.status===400 || r.status===404 || r.status===409 || r.status===422)){
  clearPendingComposer(target,id);
  if(candidate.issue_rows){
   composeNotice=r.status===409 ? 'The candidate scope changed. Review the project and imported issues before sending again.' : 'The candidate request was rejected. Check the brief, imported issues and any selected reports or source.';
  }else{
   composeNotice=r.status===409 ? 'The candidate scope or reports changed. Review the project and reports before sending again.' : 'The candidate request was rejected. Check the brief and source details.';
  }
  return;
 }
 if(!r.ok){const quotedChoiceConflict=target==='root' && !!reply && r.status===409 && (await r.text()).trim()===JSON.stringify({error:'conflicting state: select an offered option on this product question'});if(quotedChoiceConflict || r.status===400 || r.status===404 || (fileProject && (r.status===413 || r.status===422))){clearPendingComposer(target,id);if(r.status===413){fileErrors.set(target,'Forward up to 32 files and 32 MiB total, including at most 16 images. Split larger sets into separate messages.');}else if(r.status===422){fileErrors.set(target,'The project is unavailable. Choose another project or keep the files in Root chat.');await refresh();}else if(quotedChoiceConflict){composeNotice=choiceReplyNotice;}else composeNotice=`Message rejected (${r.status}). Edit it and try again.`;return;}if(r.status===409){conflicts.add(target);if(sendScrollIntent?.id===id)sendScrollIntent=null;}throw new Error(`Delivery not confirmed (${r.status}). Check status before trying again.`);}
 if(candidate?.approval_before_start){
  if(sendScrollIntent?.id===id)sendScrollIntent=null;
  setCommandReceipt(target,r.status===201?'Awaiting your approval in Root.':'The proposal is in Root.',true);
 }else{
  confirmSendScroll(target,id);
 }
 if(candidate)candidateComposer.reset();
 storePendingCandidate(target);
 if(channelDraft(target).trim()===text) clearDraft(target);sessionStorage.removeItem('pending-id:'+target);sessionStorage.removeItem('pending-text:'+target);if(draftReply(target)===reply)sessionStorage.removeItem(replyKey(target));sessionStorage.removeItem('pending-reply:'+target);sessionStorage.removeItem('pending-mentions:'+target);sessionStorage.removeItem(dismissedPendingReplyKey(target));sessionStorage.removeItem('pending-files:'+target);sessionStorage.removeItem(pendingFileProjectKey(target));setDraftFiles(target,[]);if(refreshInFlight)await refreshInFlight;await refresh();
 if(candidate?.approval_before_start && recipient===target){
  const approval=supplementalApprovalMessage(id,candidate.project_id);
  if(approval)await jumpToDecision({messageId:approval.id,roomId:approval.room_id});
 }
 }catch{await refresh();}finally{sending=false;sendTarget='';render();}}
function resizeComposer(input:HTMLTextAreaElement):void {
 input.style.height='auto';
 input.style.height=`${input.scrollHeight}px`;
}
narrowLayout.addEventListener('change',()=>{mobileNav=false;readReceipts.contextChanged();render();});
document.addEventListener('scroll',event=>{const scroll=app.querySelector<HTMLElement>('#chat-scroll');if(!routePending && event.target===scroll && scroll && (!resizeAnchor || (resizeAnchor.width===window.innerWidth && resizeAnchor.height===window.innerHeight)))rememberScroll(scroll);},{capture:true,passive:true});
window.addEventListener('resize',()=>{const input=app.querySelector<HTMLTextAreaElement>('#message');if(input)resizeComposer(input);requestAnimationFrame(restoreResizeAnchor);});
function closeAttachmentMenu(restoreFocus=false):void {
 attachmentMenuTarget='';
 const menu=app.querySelector<HTMLElement>('#attachment-menu');
 if(!menu || menu.hidden)return;
 menu.hidden=true;const button=app.querySelector<HTMLButtonElement>('#attach-files');button?.setAttribute('aria-expanded','false');if(restoreFocus)button?.focus();
}
document.addEventListener('pointerdown',e=>{if(!(e.target instanceof Node) || !app.querySelector('.attachment-control')?.contains(e.target))closeAttachmentMenu();});
document.addEventListener('keydown',e=>{const menu=app.querySelector<HTMLElement>('#attachment-menu');if(e.key==='Escape' && menu && !menu.hidden){e.preventDefault();e.stopPropagation();closeAttachmentMenu(true);}},true);
const readReceipts = new ReadReceipts({messages:()=>state.messages,recipient:()=>recipient,obstructed:()=>!setupReady || settingsOpen || debugOpen || !selectionReady || mobileNav || !!document.querySelector('dialog.attachment-preview[open]'),eligible:m=>readable(m as Message),refresh});
window.addEventListener('popstate',()=>showLocation());
render(); void checkSetup();
window.setInterval(()=>{if(!document.hidden && (!setupReady || pendingSourceReload))void checkSetup();},2000);
window.setInterval(()=>{if(setupReady && !document.hidden && !settingsOpen && !settingsDirty && !savingGuard)void loadWeeklyUsage();},60000);
window.setInterval(()=>{if(setupReady && !document.hidden)void updateRequest();},5000);
let pollActivity: {target:string; projects:Project[]; jobs:Job[]; tasks:Task[]; delay:number} | undefined;
function pollDelay():number {
 if(loading || stateStale)return 5000;
 if(!stateCaughtUp)return 1000;
 if(!pollActivity || pollActivity.target !== recipient || pollActivity.projects !== state.projects ||
    pollActivity.jobs !== state.jobs || pollActivity.tasks !== state.tasks){
  pollActivity = {target:recipient, projects:state.projects, jobs:state.jobs, tasks:state.tasks, delay:agentActivity(recipient).busy ? 2000 : 5000};
 }
 return pollActivity.delay;
}

// Refresh in the background without interrupting a draft or an in-flight send.
window.setInterval(()=>{if(setupReady && !document.hidden && !sending && Date.now()-lastPoll >= pollDelay()) void refresh();},1000);
