export type CommandJob = {id:string; kind:string; status:string; task_title?:string; enqueued_at:number|null};
type Command = {attempt:number; command:string; cwd?:string; status:string; started_at:number|null; ended_at:number|null; exit_code:number|null};
type History = {commands?:Command[]; command_history_limited?:boolean};

const statusLabels:Record<string,string> = {
 running:'Running', completed:'Completed', failed:'Failed', interrupted:'Interrupted',
 unknown:'Outcome unknown', uncertain:'Outcome uncertain', superseded:'Superseded',
 pending:'Pending', submitted:'Submitted',
};
const date = (timestamp:number) => new Date(timestamp).toLocaleString();

export function renderCommandJob(job:CommandJob): HTMLDetailsElement {
 const details=document.createElement('details');
 details.className='debug-job';
 details.dataset.commandJob=job.id;
 const summary=document.createElement('summary');
 const title=document.createElement('strong');
 title.textContent=job.task_title || job.kind.replaceAll('_',' ');
 const info=document.createElement('small');
 info.textContent=[job.kind.replaceAll('_',' '),statusLabels[job.status] || job.status,job.enqueued_at===null?'':date(job.enqueued_at),job.id.slice(0,8)].filter(Boolean).join(' · ');
 summary.append(title,info);
 const list=document.createElement('div');
 list.setAttribute('aria-live','polite');
 const refresh=document.createElement('button');
 refresh.type='button';
 refresh.textContent='Refresh commands';
 details.append(summary,list,refresh);

 let loaded=false;
 let pending:AbortController|undefined;
 async function show() {
  pending?.abort();
  const controller=new AbortController();
  pending=controller;
  list.textContent='Loading commands…';
  refresh.disabled=true;
  const timer=window.setTimeout(()=>controller.abort(),8000);
  try {
   const response=await fetch(`/api/jobs/${encodeURIComponent(job.id)}/timing`,{cache:'no-store',signal:controller.signal});
   if(!response.ok)throw new Error('Command history unavailable');
   const history=await response.json() as History;
   if(pending!==controller || !details.open || !details.isConnected)return;
   loaded=true;
   const commands=history.commands ?? [];
   if(!commands.length){list.textContent='No commands observed for this job.';return;}
   const entries=document.createElement('ol');
   for(const entry of commands){
    const item=document.createElement('li');
    const code=document.createElement('code');
    code.textContent=entry.command;
    const metadata=document.createElement('small');
    metadata.textContent=[
     `Attempt ${entry.attempt}`, statusLabels[entry.status] || 'Outcome unknown',
     entry.cwd?`Directory ${entry.cwd}`:'',
     entry.started_at!==null?`Started ${date(entry.started_at)}`:'',
     entry.ended_at!==null?`Ended ${date(entry.ended_at)}`:'',
     entry.exit_code!==null?`Exit code ${entry.exit_code}`:'',
    ].filter(Boolean).join(' · ');
    item.append(code,metadata);
    entries.append(item);
   }
   list.replaceChildren(entries);
   if(history.command_history_limited){
    const notice=document.createElement('p');
    notice.textContent='Recording limit reached. Additional commands may be omitted.';
    list.append(notice);
   }
  } catch {
   if(pending===controller && details.open && details.isConnected)list.textContent='Command history unavailable. Try refreshing.';
  } finally {
   window.clearTimeout(timer);
   if(pending===controller){pending=undefined;refresh.disabled=false;}
  }
 }
 details.ontoggle=()=>{
  if(details.open && !loaded && !pending)void show();
  if(!details.open){pending?.abort();pending=undefined;refresh.disabled=false;}
 };
 refresh.onclick=()=>void show();
 return details;
}
