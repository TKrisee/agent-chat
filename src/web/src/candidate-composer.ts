import './candidate-composer.css';

type Project = {id:string; name:string};
type Report = {id:string; title:string};
type PinnedModule = {path:string; revision:string};
type CandidateSource = {
 source_root:string;
 source_revision:string;
 source_paths:string[];
 hydrate_lfs?:true;
 submodules?:PinnedModule[];
};
export type LocalCandidate = {project_id:string; report_ids:string[]; source?:CandidateSource};

const reportLimit = 8;
const pickerMedia = 'text/tab-separated-values';

export class CandidateComposer {
 readonly element = document.createElement('details');
 private readonly body = document.createElement('fieldset');
 private readonly project = document.createElement('select');
 private readonly reports = document.createElement('div');
 private readonly status = document.createElement('div');
 private readonly root = document.createElement('input');
 private readonly revision = document.createElement('input');
 private readonly paths = document.createElement('textarea');
 private readonly hydrateLFS = document.createElement('input');
 private readonly modules = document.createElement('textarea');
 private readonly moduleControls = document.createElement('div');
 private projectKey = '';
 private loading = false;
 private request = 0;
 private available:Report[] = [];
 private selected = new Set<string>();

 constructor() {
  const title = document.createElement('summary');
  title.textContent = 'Local candidate';
  this.element.className = 'candidate-composer';
  const legend = document.createElement('legend');
  legend.textContent = 'Build from accepted reports';
  this.body.append(legend);
  this.project.append(new Option('Choose a project', ''));
  this.body.append(this.label('Candidate project',this.project));
  this.project.addEventListener('change',()=>void this.load());
  this.status.setAttribute('role','status');
  this.body.append(this.status, this.reports);

  const source = document.createElement('details');
  const sourceLabel = document.createElement('summary');
  sourceLabel.textContent = 'Pin original source (optional)';
  this.root.placeholder = '/path/to/local/repository';
  this.revision.placeholder = 'Full commit SHA';
  this.paths.rows = 3;
  source.append(sourceLabel, this.label('Local source repository',this.root),
   this.label('Source revision',this.revision), this.label('Source paths (one per line)',this.paths));
  this.hydrateLFS.type='checkbox';
  this.modules.rows=3;
  this.moduleControls.hidden=true;
  this.moduleControls.append(this.label('Pinned local submodules (path and full commit SHA per line)',this.modules));
  this.hydrateLFS.addEventListener('change',()=>{this.moduleControls.hidden=!this.hydrateLFS.checked;});
  source.append(this.label('Use locally available Git LFS files',this.hydrateLFS),this.moduleControls);
  this.body.append(source);
  this.element.append(title,this.body);
 }

 private label(text:string, input:HTMLElement):HTMLLabelElement {
  const label = document.createElement('label');
  label.append(text,input);
  return label;
 }

 focusedControl():HTMLElement|undefined {
  const active = document.activeElement;
  return active instanceof HTMLElement && this.element.contains(active) ? active : undefined;
 }

 mount(host:HTMLElement, projects:Project[], eligible:boolean, pending:boolean):void {
  this.element.hidden = !eligible || projects.length===0;
  this.body.disabled = pending;
  if (this.element.hidden) return;
  const key = projects.map(item=>item.id+'\t'+item.name).join('\n');
  if (key !== this.projectKey) {
   this.projectKey = key;
   const previous = this.project.value;
   this.project.replaceChildren(new Option('Choose a project',''),
    ...projects.map(item=>new Option(item.name,item.id)));
   if (projects.some(item=>item.id===previous)) this.project.value=previous;
   else if (previous) void this.load();
  }
  host.append(this.element);
 }

 private async load(retainSelection=false):Promise<void> {
  const project=this.project.value;
  const request = ++this.request;
  const previous = retainSelection ? new Set(this.selected) : new Set<string>();
  this.available=[];
  this.selected.clear();
  this.reports.replaceChildren();
  this.loading=!!project;
  this.status.textContent=project ? 'Loading accepted reports…' : '';
  if (!project) return;
  try {
   const response = await fetch('/api/local-candidate/reports?'+new URLSearchParams({project_id:project}),{headers:{Accept:pickerMedia}});
   if (!response.ok || response.headers.get('Content-Type')?.split(';')[0]!==pickerMedia) throw new Error();
   const reports = (await response.text()).split('\n').filter(Boolean).map(line=>{
    const separator=line.indexOf('\t');
    if (separator<=0 || separator===line.length-1) throw new Error();
    return {id:line.slice(0,separator),title:line.slice(separator+1).trim()};
   });
   if (request!==this.request) return;
   this.available=reports;
   for (const report of reports) if (previous.has(report.id)) this.selected.add(report.id);
   this.paint();
   this.status.textContent = reports.length ? '' : 'No eligible accepted reports in this project.';
  } catch {
   if (request!==this.request) return;
   this.status.textContent='Could not load accepted reports.';
   const retry=document.createElement('button');
   retry.type='button';
   retry.textContent='Try again';
   retry.onclick=()=>void this.load();
   this.reports.append(retry);
  } finally {
   if (request===this.request) this.loading=false;
  }
 }

 private paint():void {
  const fields = document.createElement('fieldset');
  const legend = document.createElement('legend');
  legend.textContent='Accepted reports';
  fields.append(legend);
  for (const report of this.available) {
   const checkbox = document.createElement('input');
   checkbox.type='checkbox';
   checkbox.checked=this.selected.has(report.id);
   checkbox.addEventListener('change',()=>{
    if (!checkbox.checked) this.selected.delete(report.id);
    else if (this.selected.size<reportLimit) this.selected.add(report.id);
    else checkbox.checked=false;
    this.status.textContent=this.selected.size===reportLimit ? 'Up to 8 reports per candidate.' : '';
   });
   const label = document.createElement('label');
   label.append(checkbox,report.title);
   fields.append(label);
  }
  const refresh = document.createElement('button');
  refresh.type='button';
  refresh.textContent='Refresh reports';
  refresh.onclick=()=>void this.load(true);
  this.reports.replaceChildren(...(this.available.length ? [fields,refresh] : [refresh]));
 }

 value():LocalCandidate | string | undefined {
  if (!this.element.open || this.element.hidden) return;
  if (!this.project.value) return 'Choose a project or close Local candidate to send a regular message.';
  if (this.loading) return 'Wait for the accepted reports to load.';
  if (!this.selected.size) return 'Choose at least one accepted report.';
  const source_root=this.root.value.trim();
  const source_revision=this.revision.value.trim();
  const source_paths=this.paths.value.split('\n').map(line=>line.trim()).filter(Boolean);
  if ((source_root || source_revision || source_paths.length || this.hydrateLFS.checked) && (!source_root || !source_revision || !source_paths.length)) {
   return 'Enter the source repository, revision and paths, or leave all three blank.';
  }
  const value:LocalCandidate={project_id:this.project.value,report_ids:[...this.selected]};
  if (source_root) {
   value.source={source_root,source_revision,source_paths};
   if (this.hydrateLFS.checked) {
    value.source.hydrate_lfs=true;
    const submodules:PinnedModule[]=[];
    for (const line of this.modules.value.split('\n').map(line=>line.trim()).filter(Boolean)) {
     const pin=/^(.+?)\s+([0-9a-f]{40})$/.exec(line);
     if (!pin) return 'Enter a local submodule path followed by its full commit SHA on each line.';
     submodules.push({path:pin[1],revision:pin[2]});
    }
    if (submodules.length>4) return 'Select up to four pinned local submodules.';
    if (submodules.length) value.source.submodules=submodules;
   }
  }
  return value;
 }

 reset():void {
  ++this.request;
  this.element.open=false;
  this.project.value='';
  this.root.value='';
  this.revision.value='';
  this.paths.value='';
  this.hydrateLFS.checked=false;
  this.modules.value='';
  this.moduleControls.hidden=true;
  this.available=[];
  this.selected.clear();
  this.reports.replaceChildren();
  this.status.textContent='';
  this.loading=false;
 }
}

export function storePendingCandidate(target:string, value?:LocalCandidate):void {
 const key='pending-candidate:'+target;
 if (!value) {
  sessionStorage.removeItem(key);
  return;
 }
 const data = new URLSearchParams({project:value.project_id});
 for (const id of value.report_ids) data.append('report',id);
 if (value.source) {
  data.set('root',value.source.source_root);
  data.set('revision',value.source.source_revision);
  for (const path of value.source.source_paths) data.append('path',path);
  if (value.source.hydrate_lfs) data.set('hydrate_lfs','yes');
  for (const module of value.source.submodules || []) {
   data.append('submodule_path',module.path);
   data.append('submodule_revision',module.revision);
  }
 }
 sessionStorage.setItem(key,data.toString());
}

export function readPendingCandidate(target:string):LocalCandidate|undefined {
 const raw=sessionStorage.getItem('pending-candidate:'+target);
 if (!raw) return;
 const data=new URLSearchParams(raw);
 const value:LocalCandidate={project_id:data.get('project')||'',report_ids:data.getAll('report')};
 const root=data.get('root');
 const revision=data.get('revision');
 if (root && revision) {
  value.source={source_root:root,source_revision:revision,source_paths:data.getAll('path')};
  if (data.get('hydrate_lfs')==='yes') {
   value.source.hydrate_lfs=true;
   const paths=data.getAll('submodule_path');
   const revisions=data.getAll('submodule_revision');
   if (paths.length && paths.length===revisions.length) {
    value.source.submodules=paths.map((path,i)=>({path,revision:revisions[i]!}));
   }
  }
 }
 return value;
}
