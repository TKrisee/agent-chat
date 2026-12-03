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
