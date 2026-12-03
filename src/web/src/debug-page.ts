import {renderCommandJob, type CommandJob} from './job-command-history';
import './debug-page.css';

type DebugProject={id:string;name:string};
type DebugAgent={id:string;name:string};
type JobPage={jobs:CommandJob[];next_before?:string};

function option(value:string,label:string):HTMLOptionElement {
 const element=document.createElement('option');
 element.value=value;
 element.textContent=label;
 return element;
}

export class DebugPage {
 readonly element=document.createElement('section');
 private project=document.createElement('select');
 private agent=document.createElement('select');
 private listing=document.createElement('div');
 private status=document.createElement('p');
 private next=document.createElement('button');
 private refresh=document.createElement('button');
 private projectKey='';
 private cursor='';
 private request:AbortController|undefined;
 private active=false;
 private loaded=false;
 private interrupted=false;

 constructor(){
  this.element.className='debug-page';
  this.element.setAttribute('aria-label','Debug command history');
  const controls=document.createElement('div');
  controls.className='debug-controls';
  for(const [text,select] of [['Project',this.project],['Agent',this.agent]] as const){
   const label=document.createElement('label');
   label.textContent=text;
   label.append(select);
   controls.append(label);
  }
  this.refresh.type='button';
  this.refresh.textContent='Refresh';
  this.refresh.onclick=()=>this.agent.value?void this.loadJobs(false):void this.loadAgents();
  controls.append(this.refresh);
  const title=document.createElement('h2');
  title.textContent='Command history';
  this.status.setAttribute('aria-live','polite');
  this.next.type='button';
  this.next.textContent='Load older jobs';
  this.next.hidden=true;
  this.next.onclick=()=>void this.loadJobs(true);
  this.project.onchange=()=>void this.loadAgents();
  this.agent.onchange=()=>{if(this.agent.value)void this.loadJobs(false);else this.resetListing('Select an agent to see recorded commands.');};
  this.element.append(controls,title,this.status,this.listing,this.next);
 }

 setProjects(projects:DebugProject[]):void {
  const nameKey=projects.map(p=>p.id+'\0'+p.name).join('\u0001');
  if(nameKey!==this.projectKey || this.project.options.length===0){
   const current=this.project.value;
   this.projectKey=nameKey;
   this.project.replaceChildren(option('','Root conversations'),...projects.map(p=>option(p.id,p.name)));
   if(projects.some(p=>p.id===current))this.project.value=current;
   else if(current && this.active)void this.loadAgents();
  }
 }

 activate(active:boolean):void {
  this.active=active;
  if(!active){
   this.interrupted=!!this.request;
   this.request?.abort();
   this.request=undefined;
   if(!this.loaded)this.resetListing('');
   return;
  }
  if(this.interrupted && this.loaded && this.agent.value){
   this.interrupted=false;
   void this.loadJobs(false);
   return;
  }
  this.interrupted=false;
  if(!this.loaded && !this.request)void this.loadAgents();
 }

 private resetListing(text:string):void {
  this.request?.abort();
  this.request=undefined;
  this.listing.replaceChildren();
  this.cursor='';
  this.next.hidden=true;
  this.status.textContent=text;
 }

 private async fetchPage<T>(query:URLSearchParams,controller:AbortController):Promise<T> {
  const timeout=window.setTimeout(()=>controller.abort(),8000);
  try {
   const response=await fetch(`/api/debug/command-jobs?${query}`,{cache:'no-store',signal:controller.signal});
   if(!response.ok)throw new Error('Command history could not be loaded');
   return await response.json() as T;
  } finally {
   window.clearTimeout(timeout);
  }
 }

 private async loadAgents():Promise<void> {
  this.loaded=false;
  this.resetListing('Loading agents…');
  this.agent.disabled=true;
  this.agent.replaceChildren(option('','Select an agent'));
  const controller=new AbortController();
  this.request=controller;
  try {
   const page=await this.fetchPage<{agents:DebugAgent[]}>(new URLSearchParams({project_id:this.project.value}),controller);
   if(this.request!==controller || !this.active)return;
   this.loaded=true;
   this.agent.append(...page.agents.map(item=>option(item.id,item.name)));
   this.agent.disabled=page.agents.length===0;
   if(!this.project.value && page.agents.some(item=>item.id==='root')){
    this.agent.value='root';
    void this.loadJobs(false);
   } else this.status.textContent=page.agents.length?'Select an agent to see recorded commands.':'No agents are available for this project.';
  } catch {
   if(this.request===controller && this.active)this.status.textContent='Could not load agents. Use Refresh to try again.';
  } finally {
   if(this.request===controller)this.request=undefined;
  }
 }

 private async loadJobs(older:boolean):Promise<void> {
  if(!this.active || !this.agent.value || (older && !this.cursor))return;
  if(!older)this.resetListing('');
  const controller=new AbortController();
  this.request?.abort();
  this.request=controller;
  const query=new URLSearchParams({project_id:this.project.value, agent_id:this.agent.value});
  if(older)query.set('before',this.cursor);
  this.next.disabled=true;
  this.status.textContent='Loading command history…';
  try {
   const page=await this.fetchPage<JobPage>(query,controller);
   if(this.request!==controller || !this.active)return;
   const results=page.jobs.map(renderCommandJob);
   this.listing.append(...results);
   if(!older && results[0])results[0].open=true;
   this.cursor=page.next_before || '';
   this.next.hidden=!this.cursor;
   this.status.textContent=this.listing.children.length?'':'No commands recorded for this project and agent.';
  } catch {
   if(this.request===controller && this.active)this.status.textContent='Could not load command history. Use Refresh to try again.';
  } finally {
   if(this.request===controller){this.request=undefined;this.next.disabled=false;}
  }
 }
}
