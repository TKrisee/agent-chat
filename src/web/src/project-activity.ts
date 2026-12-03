/** Compact project overview; messages remain scoped to the selected room. */
export type ActivityProject = {id:string; name:string; po_id:string; goal_objective?:string; goal_status?:string; workspace_budget_mib?:number};
export type ActivityAgent = {id:string; name:string; role:string; project_id:string; status:string; model?:string; model_provider?:string; model_provider_label?:string; parent_id?:string; one_shot_retired?:boolean; retired?:boolean};
export type WorkspaceStorage = {workspace?:string; baseline_bytes:number; total_bytes:number; changed?:{path:string; size_bytes:number}[]; limited:boolean; complete:boolean};
export type ActivityJob = {id:string; agent_id:string; project_id:string; task_id:string; status:string; diagnostic?:string; source_id?:string; kind?:string; superseded?:boolean; provider_unavailable?:boolean; saved_scope_fulfillment?:{implementation_report_id:string; validation_report_id:string}; workspace_storage?:WorkspaceStorage; retired?:boolean};
export type ActivityMessage = {id:string; room_id:string; sender:string; recipient:string; text:string; at:string; project_id?:string};
export type ActivityTask = {id:string; project_id:string; title:string; status:string; owner_id:string; waiting_on_dependencies?:boolean; waiting_on_approval?:boolean; retry_handoff_eligible?:boolean; continue_po_eligible?:boolean; retired?:boolean};
export type ActivityState = {projects:ActivityProject[]; agents:ActivityAgent[]; jobs:ActivityJob[]; messages:ActivityMessage[]; tasks:ActivityTask[]};
export type WorkspaceBudgetEditor = {draft?:string; saving?:boolean; notice?:string; error?:boolean};
export const maxWorkspaceBudgetMiB = 1_048_576;
export function isArchivedAgent(agent:ActivityAgent, project?:ActivityProject):boolean {
 return agent.retired===true || agent.status==='retired' ||
  (agent.role==='po' && !!project?.po_id && agent.id!==project.po_id);
}
export function needsBatchReviewReconciliation(job:ActivityJob):boolean {
 return job.kind==='review' && job.status==='pending' && !job.retired && !job.superseded &&
  (job.diagnostic==='Batched review needs reconciliation; ask Root before retrying.' ||
   job.diagnostic==='Batched review outcome uncertain; ask Root for reconciliation before retrying.');
}
const escape = (value:unknown) => String(value ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]!));
const short = (value:string, limit:number) => Array.from(value).slice(0,limit).join('') + (Array.from(value).length > limit ? '…' : '');
const time = (at:string) => {const d=new Date(at);return Number.isNaN(d.getTime())?'':d.toLocaleString(undefined,{month:'short',day:'numeric',hour:'numeric',minute:'2-digit'});};

const sizeFormat = new Intl.NumberFormat(undefined,{maximumFractionDigits:2});
function bytesLabel(bytes:number):string {
 const units=['B','KiB','MiB','GiB','TiB','PiB'];
 let unit=0;
 while(bytes>=1024 && unit<units.length-1){bytes/=1024;unit++;}
 return `${sizeFormat.format(bytes)} ${units[unit]}`;
}

function renderWorkspaceBudget(project:ActivityProject, open:boolean, editor?:WorkspaceBudgetEditor):string {
 const limit=project.workspace_budget_mib || 0;
 return `<details data-diagnostic="panel:storage:${escape(project.id)}" ${open?'open':''}>
  <summary>Workspace storage <small>${limit?`${limit.toLocaleString()} MiB`:'Off'}</small></summary>
  <form class="pa-budget" data-workspace-budget="${escape(project.id)}">
   <label for="workspace-budget-limit">Workspace budget (MiB)</label>
   <div><input type="number" id="workspace-budget-limit" name="limit_mib" min="0" max="${maxWorkspaceBudgetMiB}" step="1" placeholder="Off" value="${escape(editor?.draft ?? (limit || ''))}" aria-describedby="workspace-budget-help" ${editor?.saving?'disabled':''}>
   <button type="submit" id="workspace-budget-save" ${editor?.saving?'disabled':''}>${editor?.saving?'Saving…':'Save'}</button></div>
   <p id="workspace-budget-help">Applies to newly started runs in exclusive managed workspaces. Agent Chat samples logical file sizes during supervision. Leave blank to turn it off.</p>
   <p class="pa-budget-notice ${editor?.error?'pa-storage-alert':''}" role="status">${escape(editor?.notice)}</p>
  </form>
 </details>`;
}

function renderStorageReport(job:ActivityJob, storage:WorkspaceStorage, agent:string, open:boolean):string {
 const files=(storage.changed ?? []).map(file=>`<li><code>${escape(file.path)}</code> <span>${escape(bytesLabel(file.size_bytes))}</span></li>`).join('');
 return `<details class="pa-storage-report" data-diagnostic="workspace-job:${escape(job.id)}" ${open?'open':''}>
  <summary>Workspace · ${escape(bytesLabel(storage.total_bytes))}${storage.limited?' <span class="pa-storage-alert">Cleanup needed</span>':''}</summary>
  <p>${escape(agent)} · Job <code>${escape(job.id)}</code></p>
  ${storage.workspace?`<p><code>${escape(storage.workspace)}</code></p>`:''}
  <p>Baseline ${escape(bytesLabel(storage.baseline_bytes))} · Sampled logical sizes${storage.complete?'':' · Observation incomplete'}</p>
  ${files?`<p>Largest changed files (relative to workspace)</p><ul class="pa-storage-files">${files}</ul>`:''}
 </details>`;
}

export function renderProjectActivity(state:ActivityState, projectId:string, roomId:string, open:Set<string>, statusFor:(id:string)=>{label:string;active:boolean}, diagnostics:(task:ActivityTask)=>string, budgetEditor?:WorkspaceBudgetEditor):string {
 const project=state.projects.find(p=>p.id===projectId);
 if(!project)return '';
 const agents=state.agents.filter(a=>a.project_id===projectId);
 const root=state.agents.find(a=>a.id==='root');
 const members=root?[root,...agents.filter(a=>a.id!==root.id)]:agents;
 const who=(id:string)=>id==='operator'?'You':id==='service'?'Agent Chat':members.find(a=>a.id===id)?.name || id;
 const jobs=state.jobs.filter(j=>j.project_id===projectId && !j.retired);
 const cleanupTasks=new Set(jobs.filter(job=>job.workspace_storage?.limited).map(job=>job.task_id));
 const batchReviewTasks=new Set(jobs.filter(needsBatchReviewReconciliation).map(job=>job.task_id));
 const projectTasks=state.tasks.filter(t=>t.project_id===projectId && !t.retired);
 const tasks=[...projectTasks.slice(0,-5).filter(task=>cleanupTasks.has(task.id) || batchReviewTasks.has(task.id)),...projectTasks.slice(-5)].reverse();
 const isOpen=(key:string)=>open.has(key)?'open':'';
 const teamRow=(a:ActivityAgent)=>{const status=statusFor(a.id);const model=a.model?[a.model,a.model_provider_label || a.model_provider].filter(Boolean).join(' · '):'';return `<li><span class="activity-dot ${status.active?'busy':''}" aria-hidden="true"></span><strong>${escape(a.name)}</strong><small>${escape(a.role)} · ${escape(status.label)}${model?`<span class="pa-model">${escape(model)}</span>`:''}</small></li>`;};
 const team=members.filter(a=>!isArchivedAgent(a,project) && !a.one_shot_retired).map(teamRow).join('');
 const work=tasks.map(t=>{
  const taskJobs=jobs.filter(j=>j.task_id===t.id);
  const latest=taskJobs.filter(j=>!j.superseded).at(-1);
  const fulfillment=latest?.saved_scope_fulfillment;
  const status=fulfillment?'Satisfied via accepted reports':batchReviewTasks.has(t.id)?'Needs attention':t.waiting_on_dependencies?'Waiting on dependencies':t.waiting_on_approval?'Waiting on decision':latest?.status==='pending' && latest.provider_unavailable?'Provider unavailable':latest && ['pending','submitted','running'].includes(latest.status)?({pending:'Queued',submitted:'Starting',running:'Working'} as Record<string,string>)[latest.status]:latest?.status==='uncertain'?'Needs attention':latest?.status==='completed' && latest.diagnostic?.trim()?'Failed':t.status;
  const storage=taskJobs.reverse().map(j=>j.workspace_storage?renderStorageReport(j,j.workspace_storage,who(j.agent_id),open.has('workspace-job:'+j.id)):'').join('');
  return `<li><strong>${escape(t.title)}</strong><small>${escape(status)} · ${escape(who(t.owner_id))}</small>${fulfillment?`<details><summary>Original worker never started</summary><p>Implementation report ${escape(fulfillment.implementation_report_id)}</p><p>Validation report ${escape(fulfillment.validation_report_id)}</p></details>`:''}${diagnostics(t)}${storage}</li>`;
 }).join('');
 const messages=state.messages.filter(m=>m.room_id===roomId).slice(-8).reverse();
 const exchanges=messages.map(m=>`<li><small>${escape(who(m.sender))} · ${escape(time(m.at))}</small><p>${escape(short(m.text,180))}</p></li>`).join('');
 const goal=project.goal_objective?`<details data-diagnostic="panel:goal:${escape(projectId)}" ${isOpen('panel:goal:'+projectId)}><summary>PO goal <small>${escape(project.goal_status || '')}</small></summary><p class="pa-goal">${escape(project.goal_objective)}</p></details>`:'';
 const cleanupCount=tasks.filter(task=>cleanupTasks.has(task.id)).length;
 return `<section class="project-activity" aria-label="${escape(project.name)} activity"><h2>${escape(project.name)}</h2><h3>Team</h3>${team?`<ul class="pa-team">${team}</ul>`:'<p class="pa-empty">No team members available yet.</p>'}${goal}${renderWorkspaceBudget(project,open.has('panel:storage:'+projectId),budgetEditor)}<details data-diagnostic="panel:work:${escape(projectId)}" ${isOpen('panel:work:'+projectId)}><summary>Work <small>${cleanupCount?`${cleanupCount} ${cleanupCount===1?'needs':'need'} cleanup`:tasks.length}</small></summary>${work?`<ul class="pa-work">${work}</ul>`:'<p class="pa-empty">No recent work to show yet.</p>'}</details><details data-diagnostic="panel:activity:${escape(projectId+':'+roomId)}" ${isOpen('panel:activity:'+projectId+':'+roomId)}><summary>Activity</summary>${exchanges?`<ol class="pa-exchanges">${exchanges}</ol>`:'<p class="pa-empty">No messages in this conversation yet.</p>'}</details></section>`;
}
