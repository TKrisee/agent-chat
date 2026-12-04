import { spawnSync } from 'node:child_process';
import { test, expect } from './fixture.js';

test('Root composer selects accepted reports and sends a standalone candidate request', async ({page, serviceURL})=>{
 const reportA='11111111-1111-4111-8111-111111111111';
 const reportB='22222222-2222-4222-8222-222222222222';
 const modulePath='evidence/vendor module';
 const moduleRevision='fedcba9876543210fedcba9876543210fedcba98';
 let pickerCalls=0;
 const submissions=[];
 await page.route('**/api/local-candidate/reports?*',async route=>{
  expect(new URL(route.request().url()).searchParams.get('project_id')).toBe('candidate-fixture');
  expect(route.request().headers().accept).toBe('text/tab-separated-values');
  pickerCalls++;
  await route.fulfill({contentType:'text/tab-separated-values; charset=utf-8',body:
   reportA+'\tReviewed traversal evidence\n'+reportB+'\tReviewed audio evidence\n'});
 });
 await page.route('**/api/messages',async route=>{
  if(route.request().method()!=='POST')return route.continue();
  submissions.push(route.request().postData());
  await route.fulfill({status:submissions.length===1 ? 409 : 201,body:''});
 });
 await page.goto(serviceURL);
 const composer=page.getByLabel('Message Root');
 const ordinary=page.waitForRequest(request=>request.url().endsWith('/api/messages/upload'));
 await composer.fill('Start project candidate-fixture: Compare completed work');
 await composer.press('Enter');
 await ordinary;
 await expect(page.locator('[data-project="candidate-fixture"]')).toBeVisible({timeout:20000});
 expect(pickerCalls).toBe(0);
 await page.getByText('Local candidate',{exact:true}).click();
 await page.getByLabel('Candidate project').selectOption('candidate-fixture');
 await page.getByRole('checkbox',{name:'Reviewed traversal evidence'}).check();
 await page.getByRole('checkbox',{name:'Reviewed audio evidence'}).check();
 await page.getByText('Pin original source (optional)',{exact:true}).click();
 await page.getByLabel('Local source repository').fill('/tmp/candidate-fixture-source');
 await page.getByLabel('Source revision').fill('0123456789012345678901234567890123456789');
 await page.getByLabel('Source paths (one per line)').fill('evidence');
 await composer.fill('Prepare a local candidate with the reviewed inputs.');
 await composer.press('Enter');
 await expect(page.getByText('The candidate scope or reports changed.',{exact:false})).toBeVisible();
 await expect(composer).toHaveValue('Prepare a local candidate with the reviewed inputs.');
 await expect(page.getByRole('checkbox',{name:'Reviewed traversal evidence'})).toBeChecked();
 const hydrate=page.getByRole('checkbox',{name:'Use locally available Git LFS files'});
 const modules=page.getByLabel('Pinned local submodules (path and full commit SHA per line)',{exact:true});
 await expect(hydrate).not.toBeChecked();
 await expect(modules).toBeHidden();
 await hydrate.check();
 await modules.fill(modulePath+' incomplete');
 await composer.press('Enter');
 await expect(page.getByText('Enter a local submodule path followed by its full commit SHA on each line.')).toBeVisible();
 expect(submissions).toHaveLength(1);
 await modules.fill(modulePath+' '+moduleRevision);
 await composer.press('Enter');
 await expect(composer).toHaveValue('');
 expect(submissions).toHaveLength(2);
 for(const [index,body] of submissions.entries()){
  const sourceProjection=index===0
   ? '(.local_candidate.source | (has("hydrate_lfs") or has("submodules") | not))'
   : '(.local_candidate.source.hydrate_lfs==true and .local_candidate.source.submodules==[{path:$path,revision:$revision}])';
  const checked=spawnSync('jq',['-e','--arg','first',reportA,'--arg','second',reportB,'--arg','path',modulePath,'--arg','revision',moduleRevision,
   '(.recipient=="root" and (.id|type=="string") and .text=="Prepare a local candidate with the reviewed inputs." and .local_candidate.project_id=="candidate-fixture" and .local_candidate.report_ids==[$first,$second] and .local_candidate.source.source_root=="/tmp/candidate-fixture-source" and .local_candidate.source.source_paths==["evidence"] and .reply_to==null) and '+sourceProjection],
   {input:body,encoding:'utf8'});
  expect(checked.stderr).toBe('');
  expect(checked.status).toBe(0);
 }
 const later=page.waitForRequest(request=>request.url().endsWith('/api/messages/upload'));
 await composer.fill('An ordinary note after the candidate.');
 await composer.press('Enter');
 await later;
 expect(submissions).toHaveLength(2);
});

test('imports tracker issues for one candidate brief and allows corrections before retrying', async ({page, serviceURL})=>{
 const submissions=[];
 const header='tracker_source\tissue_id\tissue_revision\ttitle\tbrief';
 const first='support-export\tHELP-10\trev-a\t<Check routing>\tSummarize routing evidence.';
 const second='support-export\tHELP-11\trev-b\tCheck intake\tVerify intake behavior.';
 const brief='Review the selected issues together and use the accepted evidence where applicable.';
 await page.route('**/api/local-candidate/reports?*',route=>
  route.fulfill({contentType:'text/tab-separated-values; charset=utf-8',body:''}));
 await page.route('**/api/messages',async route=>{
  if(route.request().method()!=='POST')return route.continue();
  submissions.push(route.request().postData());
  await route.fulfill({status:submissions.length===1 ? 409 : 201,body:''});
 });
 await page.goto(serviceURL);
 const composer=page.getByLabel('Message Root');
 const ordinary=page.waitForRequest(request=>request.url().endsWith('/api/messages/upload'));
 await composer.fill('Start project tracker-fixture: Compare completed work');
 await composer.press('Enter');
 await ordinary;
 await expect(page.locator('[data-project="tracker-fixture"]')).toBeVisible({timeout:20000});
 await page.getByText('Local candidate',{exact:true}).click();
 await page.getByLabel('Candidate project').selectOption('tracker-fixture');
 await page.getByText('Import tracker issues (optional)',{exact:true}).click();
 const paste=page.getByLabel('Paste tracker export');
 await composer.fill(brief);
 await paste.fill(header+'\n'+first+'\n'+first.replace('HELP-10','help-10'));
 await composer.press('Enter');
 await expect(page.getByText('Issue 2 duplicates help-10.',{exact:true}).first()).toBeVisible();
 expect(submissions).toHaveLength(0);

 const upload=page.getByLabel('Upload tracker export');
 await upload.setInputFiles({
  name:'issues.tsv',
  mimeType:'text/tab-separated-values',
  buffer:Buffer.from('\uFEFF'+header+'\r\n\r\n'+first+'\r\n'+second+'\r\n'),
 });
 const preview=page.getByRole('list',{name:'Imported issues'});
 await expect(preview.getByRole('listitem')).toHaveText(['HELP-10 · <Check routing>','HELP-11 · Check intake']);
 await composer.press('Enter');
 await expect(page.getByText('The candidate scope changed. Review the project and imported issues before sending again.')).toBeVisible();
 await expect(composer).toHaveValue(brief);
 await expect(preview.getByRole('listitem')).toHaveCount(2);
 expect(submissions).toHaveLength(1);
 await paste.fill(header+'\n'+first+'\n'+second.replace('rev-b','rev-c'));
 await composer.press('Enter');
 await expect(composer).toHaveValue('');
 expect(submissions).toHaveLength(2);
 for(const [index,body] of submissions.entries()){
  const checked=spawnSync('jq',['-e','--arg','brief',brief,'--arg','revision',index===0 ? 'rev-b' : 'rev-c',
   '.recipient=="root" and (.id|type=="string") and .text==$brief and .local_candidate.project_id=="tracker-fixture" and .local_candidate.report_ids==[] and .local_candidate.issue_rows==[{tracker_source:"support-export",issue_id:"HELP-10",issue_revision:"rev-a",title:"<Check routing>",brief:"Summarize routing evidence."},{tracker_source:"support-export",issue_id:"HELP-11",issue_revision:$revision,title:"Check intake",brief:"Verify intake behavior."}]'],
   {input:body,encoding:'utf8'});
  expect(checked.stderr).toBe('');
  expect(checked.status).toBe(0);
 }
});

test('can ask for one approval before starting imported candidate work', async ({page, serviceURL})=>{
 const requests=[];
 const brief='Prepare separate local exhibits.';
 await page.route('**/api/local-candidate/reports?*',route=>
  route.fulfill({contentType:'text/tab-separated-values; charset=utf-8',body:''}));
 await page.route('**/api/projects/approval-fixture/supplemental-intake-proposals',async route=>{
  requests.push(route.request().postData());
  if(requests.length===1)return route.abort();
  await route.fulfill({status:201,body:''});
 });
 await page.goto(serviceURL);
 const composer=page.getByLabel('Message Root');
 await composer.fill('Start project approval-fixture: Compare completed work');
 await composer.press('Enter');
 await expect(page.locator('[data-project="approval-fixture"]')).toBeVisible({timeout:20000});
 await page.getByText('Local candidate',{exact:true}).click();
 await page.getByLabel('Candidate project').selectOption('approval-fixture');
 await page.getByText('Import tracker issues (optional)',{exact:true}).click();
 const approval=page.getByLabel('Ask me to approve these issues before starting');
 await expect(approval).not.toBeChecked();
 await approval.check();
 await composer.fill(brief);
 await composer.press('Enter');
 await expect(page.getByText('Import exact tracker issues before requesting approval.')).toBeAttached();
 expect(requests).toHaveLength(0);
 await page.getByLabel('Paste tracker export').fill([
  'tracker_source\tissue_id\tissue_revision\ttitle\tbrief',
  'support-export\tHELP-20\trev-a\tFirst issue\tPrepare the first exhibit.',
  'support-export\tHELP-21\trev-b\tSecond issue\tPrepare the second exhibit.'
 ].join('\n'));
 await composer.press('Enter');
 await expect(page.getByText('Press Enter to retry the saved message.')).toBeAttached();
 await expect(composer).toHaveValue(brief);
 await composer.press('Enter');
 await expect(page.getByRole('status').filter({hasText:'Awaiting your approval in Root.'})).toBeVisible();
 await expect(composer).toHaveValue('');
 expect(requests).toHaveLength(2);
 expect(requests[0]).toBe(requests[1]);
 const checked=spawnSync('jq',['-e','--arg','brief',brief,
  '(.id|type)=="string" and .text==$brief and .local_candidate.project_id=="approval-fixture" and [.local_candidate.issue_rows[].issue_id]==["HELP-20","HELP-21"] and (.local_candidate|has("approval_before_start")|not)'],
  {input:requests[0],encoding:'utf8'});
 expect(checked.stderr).toBe('');
 expect(checked.status).toBe(0);
});
