// Read only the exact packet saved by older clients before an interrupted submission.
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
type LocalCandidate = {project_id:string; report_ids:string[]; source?:CandidateSource; issue_rows?:IssueRow[]; approval_before_start?:true};

export function clearPendingCandidate(target:string):void {
 sessionStorage.removeItem('pending-candidate:'+target);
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
