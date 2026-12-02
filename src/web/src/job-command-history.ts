import type {ActivityJob} from './project-activity';

type Command = {
 attempt:number; command:string; cwd?:string; status:string;
 started_at:number|null; ended_at:number|null; exit_code:number|null;
};

const escape = (value:string) => value.replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]!));

export function commandHistory(jobs:ActivityJob[], scope:string, open:Set<string>, name:(id:string)=>string):string {
 if(!jobs.length)return '';
 const viewKey='commands:'+scope;
 const entries=jobs.slice().reverse().map(job=>{
  const key=viewKey+':'+job.id;
  const label=(job.kind || 'job').replaceAll('_',' ');
  return `<details data-diagnostic="${escape(key)}" data-command-job="${escape(job.id)}" ${open.has(key)?'open':''}>
   <summary>${escape(label)} · ${escape(name(job.agent_id))} · ${escape(job.status)} <small>${escape(job.id.slice(0,8))}</small></summary>
   <div data-command-list aria-live="polite"></div>
   <button type="button" data-command-refresh>Refresh commands</button>
  </details>`;
 }).join('');
 return `<details class="job-command-history" data-diagnostic="${escape(viewKey)}" ${open.has(viewKey)?'open':''}><summary>Command history</summary>${entries}</details>`;
}

type History = {commands?:Command[]; command_history_limited?:boolean};
const history = new Map<string,Promise<History>>();
function loadCommands(id:string, refresh:boolean):Promise<History> {
 const cached=history.get(id);
 if(cached && !refresh)return cached;
 const request=async()=>{
  const response=await fetch(`/api/jobs/${encodeURIComponent(id)}/timing`,{cache:'no-store',signal:AbortSignal.timeout(8000)});
  if(!response.ok)throw new Error('Command history unavailable');
  return await response.json() as History;
 };
 const pending=request();
 history.set(id,pending);
 // Cache only across nearby application renders. A closed history never polls.
 window.setTimeout(()=>{if(history.get(id)===pending)history.delete(id);},3000);
 return pending;
}
const statusLabels:Record<string,string>={running:'Running',completed:'Completed',failed:'Failed',interrupted:'Interrupted',unknown:'Outcome unknown'};
const time=(at:number)=>new Date(at).toLocaleString();

export function bindCommandHistory(root:HTMLElement, open:Set<string>):void {
 root.querySelectorAll<HTMLDetailsElement>('details[data-command-job]').forEach(details=>{
  const id=details.dataset.commandJob!;
  const key=details.dataset.diagnostic!;
  const list=details.querySelector<HTMLElement>('[data-command-list]')!;
  const button=details.querySelector<HTMLButtonElement>('[data-command-refresh]')!;
  let latest=0;
  let loaded=false;
  async function show(refresh=false) {
   if(!details.open || !details.isConnected || !details.closest('.job-command-history[open]') || (loaded && !refresh))return;
   loaded=true;
   const version=++latest;
   list.textContent='Loading commands…';
   try {
    const page=await loadCommands(id,refresh);
    const commands=page.commands ?? [];
    if(version!==latest || !details.isConnected || !details.open)return;
    if(!commands.length){list.textContent='No commands observed for this job.';return;}
    const entries=document.createElement('ol');
    for(const entry of commands){
     const item=document.createElement('li');
     const code=document.createElement('code');
     code.textContent=entry.command;
     const metadata=document.createElement('small');
     metadata.textContent=[
      `Attempt ${entry.attempt}`,statusLabels[entry.status] || 'Outcome unknown',
      entry.cwd?`Directory ${entry.cwd}`:'',
      entry.started_at!==null?`Started ${time(entry.started_at)}`:'',
      entry.ended_at!==null?`Ended ${time(entry.ended_at)}`:'',
      entry.exit_code!==null?`Exit code ${entry.exit_code}`:'',
     ].filter(Boolean).join(' · ');
     item.append(code,metadata);
     entries.append(item);
    }
    list.replaceChildren(entries);
    if(page.command_history_limited){
     const notice=document.createElement('p');
     notice.textContent='Recording limit reached. Additional commands may be omitted.';
     list.append(notice);
    }
   }catch{
    if(version===latest && details.isConnected)list.textContent='Command history unavailable.';
   }
  }
  details.ontoggle=()=>{
   if(!details.isConnected)return;
   if(details.open){open.add(key);void show();}
   else {open.delete(key);loaded=false;latest++;}
  };
  button.onclick=()=>void show(true);
  const panel=details.closest<HTMLDetailsElement>('.job-command-history')!;
  panel.addEventListener('toggle',event=>{
   if(event.target===panel && panel.open)void show();
  });
  if(panel.open)void show();
 });
}
