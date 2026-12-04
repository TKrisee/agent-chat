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
const issueColumns = ['tracker_source','issue_id','issue_revision','title','brief'] as const;
type IssueColumn = typeof issueColumns[number];
type IssueRow = Record<IssueColumn,string>;
export type LocalCandidate = {project_id:string; report_ids:string[]; source?:CandidateSource; issue_rows?:IssueRow[]; approval_before_start?:true};

const issueExportLimit = 64 * 1024;
const issueLimits = [128,128,128,250,4096];
const trackerSourcePattern = /^[a-z0-9][a-z0-9_.:/-]{0,127}$/;
const issueIDPattern = /^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,127}$/;

function parseIssueRows(text:string):IssueRow[] | string {
 const lines=text.replace(/^\uFEFF/,'').split(/\r\n|\n|\r/).filter(line=>line.trim());
 if (!lines.length) return [];
 const encoder=new TextEncoder();
 if (encoder.encode(text).length>issueExportLimit) return 'Use a tracker export of 64 KB or less.';
 const header=lines.shift()!.split('\t').map(cell=>cell.trim());
 const indices=issueColumns.map(column=>header.indexOf(column));
 if (header.length!==issueColumns.length || indices.includes(-1)) {
  return 'Use the five tab-separated column names shown above.';
 }
 if (lines.length<2 || lines.length>12) return 'Include 2 to 12 issues.';
 const rows:IssueRow[]=[];
 const seen=new Set<string>();
 for (const [index,line] of lines.entries()) {
  const values=line.split('\t').map(cell=>cell.trim());
  if (values.length!==header.length || values.some(value=>!value)) return 'Issue '+(index+1)+' needs all five fields on one line.';
  const ordered=indices.map(i=>values[i]!);
  for (const [field,value] of ordered.entries()) {
   const limit=issueLimits[field]!;
   if (encoder.encode(value).length>limit) return 'Issue '+(index+1)+' has a '+issueColumns[field]+' longer than '+limit+' bytes.';
  }
  const [tracker_source,issue_id,issue_revision,title,brief]=ordered;
  if (!trackerSourcePattern.test(tracker_source!)) return 'Issue '+(index+1)+' has an invalid tracker source. Use lowercase letters, digits or . _ : / -.';
  if (!issueIDPattern.test(issue_id!)) return 'Issue '+(index+1)+' has an invalid issue ID. Use letters, digits or . _ : / -.';
  const key=issue_id!.toLowerCase();
  if (seen.has(key)) return 'Issue '+(index+1)+' duplicates '+issue_id+'.';
  seen.add(key);
  rows.push({tracker_source:tracker_source!,issue_id:issue_id!,issue_revision:issue_revision!,title:title!,brief:brief!});
 }
 return rows;
}

const reportLimit = 8;
const pickerMedia = 'text/tab-separated-values';

export class CandidateComposer {
 readonly element = document.createElement('details');
 private readonly body = document.createElement('fieldset');
 private readonly project = document.createElement('select');
 private readonly reports = document.createElement('div');
 private readonly status = document.createElement('div');
 private readonly issueImport = document.createElement('details');
 private readonly issueExport = document.createElement('textarea');
 private readonly issueFile = document.createElement('input');
 private readonly approvalBeforeStart = document.createElement('input');
 private readonly issueStatus = document.createElement('div');
 private readonly issuePreview = document.createElement('ul');
 private issueFileRequest = 0;
 private issueFileLoading = false;
 private issueFileError = '';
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
  legend.textContent = 'Candidate scope';
  this.body.append(legend);
  this.project.append(new Option('Choose a project', ''));
  this.body.append(this.label('Candidate project',this.project));
  this.project.addEventListener('change',()=>void this.load());
  this.status.setAttribute('role','status');
  this.body.append(this.status, this.reports);

  const issueLabel=document.createElement('summary');
  issueLabel.textContent='Import tracker issues (optional)';
  const format=document.createElement('p');
  format.textContent='Paste or upload a tab-separated export with the header tracker_source, issue_id, issue_revision, title, brief. Include 2 to 12 issues, one per line.';
  format.id='candidate-issue-format';
  this.issueExport.rows=4;
  this.issueExport.setAttribute('aria-describedby',format.id);
  this.issueFile.type='file';
  this.issueFile.accept='.tsv,.txt,text/tab-separated-values,text/plain';
  this.issueStatus.setAttribute('role','status');
  this.issuePreview.className='candidate-issue-preview';
  this.issuePreview.setAttribute('aria-label','Imported issues');
  this.issuePreview.hidden=true;
  this.issueExport.addEventListener('input',()=>{
   ++this.issueFileRequest;
   this.issueFileLoading=false;
   this.issueFileError='';
   this.updateIssuePreview();
  });
  this.issueFile.addEventListener('change',()=>void this.loadIssueFile());
  this.approvalBeforeStart.type='checkbox';
  this.issueImport.append(issueLabel,format,this.label('Paste tracker export',this.issueExport),
   this.label('Upload tracker export',this.issueFile),this.issueStatus,this.issuePreview,
   this.label('Ask me to approve these issues before starting',this.approvalBeforeStart));
  this.body.append(this.issueImport);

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

 private async loadIssueFile():Promise<void> {
  const file=this.issueFile.files?.[0];
  if (!file) return;
  this.issueFile.value='';
  const request=++this.issueFileRequest;
  this.issueFileError='';
  this.issueFileLoading=true;
  this.updateIssuePreview();
  try {
   if (file.size>issueExportLimit) {
    this.issueFileError='Use a tracker export of 64 KB or less.';
    return;
   }
   const text=new TextDecoder('utf-8',{fatal:true}).decode(await file.arrayBuffer());
   if (request===this.issueFileRequest) this.issueExport.value=text;
  } catch {
   if (request===this.issueFileRequest) this.issueFileError='Could not read the tracker export as UTF-8. Upload a UTF-8 file or paste the export.';
  } finally {
   if (request===this.issueFileRequest) {
    this.issueFileLoading=false;
    this.updateIssuePreview();
   }
  }
 }

 private issueRows():IssueRow[] | string {
  if (this.issueFileLoading) return 'Wait for the tracker export to finish loading.';
  return this.issueFileError || parseIssueRows(this.issueExport.value);
 }

 private updateIssuePreview():void {
  const rows=this.issueRows();
  const items=typeof rows==='string' ? [] : rows.map(row=>{
   const item=document.createElement('li');
   item.textContent=row.issue_id+' · '+row.title;
   return item;
  });
  this.issueStatus.textContent=typeof rows==='string' ? rows : rows.length ? rows.length+' issues ready to send together.' : '';
  this.issuePreview.replaceChildren(...items);
  this.issuePreview.hidden=!items.length;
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
  const issueRows=this.issueRows();
  if (typeof issueRows==='string') return issueRows;
  if (this.approvalBeforeStart.checked && !issueRows.length) return 'Import exact tracker issues before requesting approval.';
  if (!issueRows.length && this.loading) return 'Wait for the accepted reports to load.';
  if (!issueRows.length && !this.selected.size) return 'Choose at least one accepted report.';
  const source_root=this.root.value.trim();
  const source_revision=this.revision.value.trim();
  const source_paths=this.paths.value.split('\n').map(line=>line.trim()).filter(Boolean);
  if ((source_root || source_revision || source_paths.length || this.hydrateLFS.checked) && (!source_root || !source_revision || !source_paths.length)) {
   return 'Enter the source repository, revision and paths, or leave all three blank.';
  }
  const value:LocalCandidate={project_id:this.project.value,report_ids:[...this.selected]};
  if (issueRows.length) value.issue_rows=issueRows;
  if (this.approvalBeforeStart.checked) value.approval_before_start=true;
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
  ++this.issueFileRequest;
  this.issueFileLoading=false;
  this.issueFileError='';
  this.issueImport.open=false;
  this.approvalBeforeStart.checked=false;
  this.issueFile.value='';
  this.issueExport.value='';
  this.updateIssuePreview();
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
 if (value.approval_before_start) data.set('approval','yes');
 for (const id of value.report_ids) data.append('report',id);
 for (const row of value.issue_rows || []) {
  for (const column of issueColumns) data.append(column,row[column]);
 }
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
 if (data.get('approval')==='yes') value.approval_before_start=true;
 const issueValues=issueColumns.map(column=>data.getAll(column));
 const issueCount=issueValues[0]!.length;
 if (issueCount && issueValues.every(values=>values.length===issueCount)) {
  value.issue_rows=Array.from({length:issueCount},(_,index)=>{
   const [tracker_source,issue_id,issue_revision,title,brief]=issueValues.map(values=>values[index]!);
   return {tracker_source:tracker_source!,issue_id:issue_id!,issue_revision:issue_revision!,title:title!,brief:brief!};
  });
 }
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
