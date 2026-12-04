import { test, expect } from './fixture.js';

test('group and agent conversations stay in their own rooms', async ({ page, serviceURL }) => {
  await page.goto(serviceURL);
  const root = page.getByLabel('Message Root');
  await expect(root).toHaveAttribute('placeholder', 'Message Root');
  await expect(page.locator('.composer-heading label')).toHaveCount(0);
  await root.fill('Start project atlas: Check room visibility');
  await root.press('Enter');
  const project = page.locator('[data-project="atlas"]');
  await expect(project).toBeVisible({timeout: 20000});
  await project.click();
  const group = page.getByLabel('Message atlas chat');
  await expect(group).toHaveAttribute('placeholder', 'Message atlas chat');
  await page.setViewportSize({width: 390, height: 844});
  await expect(group).toBeVisible();
  await expect(group).toHaveAttribute('placeholder', 'Message atlas chat');
  await page.setViewportSize({width: 1280, height: 720});
  const assignmentNotice = page.getByRole('article', {name:'Agent Chat workflow notice'}).filter({hasText:'Root sent an executable assignment to the project owner.'});
  await expect(assignmentNotice).toBeVisible({timeout:20000});
  await expect(assignmentNotice.locator('[data-reply]')).toHaveCount(0);
  await expect(page.getByRole('button', {name:'View scope request'})).toHaveCount(0);
  await expect(page.locator('.chat').getByText('Check room visibility', {exact:true})).toHaveCount(0);

  const dispatchNotice = page.getByRole('article', {name:'Agent Chat workflow notice'}).filter({hasText:'The project owner queued a work item for a worker.'});
  await expect(dispatchNotice).toBeVisible({timeout:20000});
  await expect(dispatchNotice.locator('[data-reply]')).toHaveCount(0);
  await expect(dispatchNotice.getByRole('button', {name:'View scope request'})).toHaveCount(0);
  await expect(page.locator('.composer')).not.toContainText('Idle');
  await expect(page.locator('[data-agent]').first()).toHaveAttribute('aria-label', /(?:Idle|Working|Starting|Queued|Needs attention|Failed|Stopped|Status unavailable)/);
  await group.fill('Shared untagged message');
  await group.press('Enter');
  await expect(page.locator('.chat p').getByText('Shared untagged message', {exact:true})).toBeVisible();
  // The visible post can precede the send acknowledgement that unlocks group mentions.
  await expect(page.locator('#composer')).toHaveAttribute('aria-busy','false');
  await expect(group).toBeEditable();
  await expect(group).toHaveValue('');
  const lead = page.locator('[data-agent]').first();
  await expect(lead).toBeVisible();
  const leadId = await lead.getAttribute('data-agent');
  await expect(page.getByRole('button', {name:'@ Mention'})).toHaveCount(0);
  await group.pressSequentially('@');
  const choice = page.locator(`[data-mention-choice="${leadId}"]`);
  await expect(choice).toHaveAttribute('aria-selected','true');
  await expect(group).toBeFocused();
  await group.press('Enter');
  await group.press('End');
  await group.pressSequentially(' Shared tagged message');
  await group.press('Enter');
  const taggedPost = page.locator('.chat article.message').filter({has:page.locator('.message-meta strong').getByText('operator', {exact:true})}).filter({hasText:'Shared tagged message'});
  await expect(taggedPost).toHaveCount(1);
  await expect(taggedPost).toBeVisible();
  await expect(page.locator('.chat p').filter({hasText:'PO replied in the project group:'}).filter({hasText:'Shared tagged message'})).toBeVisible({timeout:20000});
  await expect(page.locator('#composer')).toHaveAttribute('aria-busy','false');
  await lead.click();
  const direct = page.locator('#message');
  const directName = await direct.getAttribute('aria-label');
  expect(directName).toMatch(/^Message .+/);
  await expect(direct).toHaveAttribute('placeholder', directName);
  await page.setViewportSize({width: 390, height: 844});
  await expect(direct).toBeVisible();
  await expect(direct).toHaveAttribute('placeholder', directName);
  await page.setViewportSize({width: 1280, height: 720});
  await expect(assignmentNotice).toHaveCount(0);
  await expect(dispatchNotice).toHaveCount(0);
  await expect(page.getByRole('button', {name:'View scope request'})).toHaveCount(0);
  await expect(page.locator('.chat').getByText('Shared untagged message', {exact:true})).toHaveCount(0);
  await expect(page.getByText('Shared tagged message', {exact:false})).toHaveCount(0);
  await expect(page.getByText('PO replied in the project group:', {exact:false})).toHaveCount(0);
  let releaseDirect;
  let directCommitted, directFinished;
  const directReady = new Promise(resolve => { directCommitted = resolve; });
  const directDone = new Promise(resolve => { directFinished = resolve; });
  await page.route('**/api/messages/upload', async route => {
    const response = await route.fetch();
    directCommitted();
    await new Promise(resolve => { releaseDirect = resolve; });
    try { await route.fulfill({response}); } finally { directFinished(); }
  });
  await direct.fill('Private direct message');
  await direct.press('Enter');
  await directReady;
  await project.click();
  await expect(page.locator('.chat p').getByText('Shared untagged message', {exact:true})).toBeVisible();
  await expect(page.getByText('Private direct message', {exact:true})).toHaveCount(0);
  await page.getByRole('link', {name:/Root conversation/}).click();
  const rootComposer=page.getByLabel('Message Root');
  await rootComposer.fill('/stop missing');
  await rootComposer.press('Enter');
  await expect(page.getByText('Project missing was not found.', {exact:false})).toBeVisible();
  await expect(rootComposer).toHaveValue('/stop missing');
  await rootComposer.fill('/stop atlas');
  let releaseStop, stopStarted, stopFinished, stopCount=0;
  const stopReady=new Promise(resolve=>{stopStarted=resolve;});
  const stopDone=new Promise(resolve=>{stopFinished=resolve;});
  await page.route('**/api/projects/atlas/stop', async route=>{
    stopCount++;
    const response=await route.fetch();
    stopStarted();
    await new Promise(resolve=>{releaseStop=resolve;});
    try { await route.fulfill({response}); } finally { stopFinished(); }
  });
  const stopResponse=page.waitForResponse(r=>r.url().endsWith('/api/projects/atlas/stop') && r.request().method()==='POST');
  await rootComposer.press('Enter');
  await stopReady;
  await rootComposer.press('Enter');
  expect(stopCount).toBe(1);
  releaseStop();
  expect((await stopResponse).status()).toBe(200);
  await stopDone;
  await page.unroute('**/api/projects/atlas/stop');
  await expect(page.getByText(/Stop requested for atlas\. \d+ jobs? remain(?:s)? submitted, running or uncertain\./)).toBeVisible();
  await expect(project.locator('small')).toHaveText(/^(stopped|stopping)$/);
  await expect(rootComposer).toHaveValue('');
  releaseDirect();
  await directDone;
  await page.unroute('**/api/messages/upload');
  await project.click();
  await lead.click();
  await expect(page.locator('.chat').getByText('Private direct message', {exact:true})).toBeVisible();
});

test('historical scope requests remain readable', async ({page, serviceURL}) => {
  const state = `{
    "projects":[{"id":"atlas","name":"Atlas","status":"running","po_id":"po"}],
    "agents":[{"id":"root","name":"Root","role":"root","status":"idle"},{"id":"po","name":"Atlas-PO","role":"po","project_id":"atlas","status":"idle"}],
    "tasks":[],
    "jobs":[],
    "messages":[{"id":"old-scope","room_id":"group:atlas","sender":"service","recipient":"group:atlas","role":"system","project_id":"atlas","notice_detail":"scope_request","text":"Root sent the project owner a request for scope assessment.","at":"2026-01-01T00:00:00Z"}]
  }`;
  await page.route('**/api/state', route=>route.fulfill({status:200,contentType:'application/json',body:state}));
  await page.route('**/api/workflow-notices/old-scope/scope-request', route=>route.fulfill({status:200,body:'Historical release checklist'}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();

  const notice = page.getByRole('article', {name:'Agent Chat workflow notice'}).filter({hasText:'request for scope assessment'});
  await notice.getByRole('button', {name:'View scope request'}).click();
  await expect(notice.locator('.scope-detail')).toContainText('Historical release checklist');
  await notice.getByRole('button', {name:'Hide scope request'}).click();
  await expect(notice.locator('.scope-detail')).toBeHidden();
});

test('project panel shows current work once and preserves earlier uncertainty', async ({page, serviceURL}) => {
  // Fixed state models an older uncertain attempt and a newer submitted attempt.
  const state = (continueEligible) => `{"projects":[{"id":"sample","name":"Sample","status":"running","po_id":"11111111-1111-4111-8111-111111111111","goal_objective":"Deliver the full goal","goal_status":"active"}],"agents":[{"id":"root","name":"Root","role":"root","project_id":"","status":"idle","model":"test"},{"id":"11111111-1111-4111-8111-111111111111","name":"Sample-PO","role":"po","project_id":"sample","status":"busy","model":"test"}],"tasks":[{"id":"22222222-2222-4222-8222-222222222222","project_id":"sample","title":"Deliver launch","status":"blocked","owner_id":"11111111-1111-4111-8111-111111111111","continue_po_eligible":${continueEligible},"resolve_hold_eligible":true},{"id":"55555555-5555-4555-8555-555555555555","project_id":"sample","title":"Finalize handoff","status":"blocked","owner_id":"11111111-1111-4111-8111-111111111111","retry_handoff_eligible":true}],"jobs":[{"id":"33333333-3333-4333-8333-333333333333","agent_id":"11111111-1111-4111-8111-111111111111","project_id":"sample","task_id":"22222222-2222-4222-8222-222222222222","status":"uncertain","diagnostic":"Earlier run outcome unknown"},{"id":"44444444-4444-4444-8444-444444444444","agent_id":"11111111-1111-4111-8111-111111111111","project_id":"sample","task_id":"22222222-2222-4222-8222-222222222222","status":"submitted"}],"messages":[{"id":"m1","room_id":"group:sample","sender":"11111111-1111-4111-8111-111111111111","recipient":"operator","role":"po","text":"@operator please review","at":"2026-01-01T00:00:00Z"},{"id":"m2","room_id":"group:sample","sender":"11111111-1111-4111-8111-111111111111","recipient":"operator","role":"po","text":"Ordinary update and email@example.com","at":"2026-01-01T00:00:01Z"},{"id":"m3","room_id":"group:sample","sender":"11111111-1111-4111-8111-111111111111","recipient":"operator","role":"po","text":"Quoted > not a ping: \`@operator\`","at":"2026-01-01T00:00:02Z"},{"id":"m4","room_id":"group:sample","sender":"operator","recipient":"operator","role":"operator","text":"@operator own message","at":"2026-01-01T00:00:03Z"},{"id":"m5","room_id":"dm:operator:root","sender":"root","recipient":"operator","role":"root","text":"@operator direct message","at":"2026-01-01T00:00:04Z"},{"id":"m6","room_id":"group:sample","sender":"11111111-1111-4111-8111-111111111111","recipient":"operator","role":"po","text":"Reply to you","reply_to":"m4","at":"2026-01-01T00:00:05Z"},{"id":"m7","room_id":"group:sample","sender":"11111111-1111-4111-8111-111111111111","recipient":"operator","role":"po","text":"Reply to teammate","reply_to":"m2","at":"2026-01-01T00:00:06Z"}]}`;
  const restorationRequestIDs=[];
  await page.route('**/api/state', route=>route.fulfill({status:200,contentType:'application/json',body:state(restorationRequestIDs.length===0)}));
  let retries=0;
  await page.route('**/api/tasks/*/retry-handoff', route=>{retries++;return route.fulfill({status:404,body:'Retired'});});
  let releasePO;
  const heldPO=new Promise(resolve=>{releasePO=resolve;});
  let continuations=0, submittedNote='', conflictedID='';
  const conflictedNote='Check the original notes';
  const restoreNote='Restore saved backlog scheduling after approval callback 66666666-6666-4666-8666-666666666666';
  await page.route('**/api/tasks/22222222-2222-4222-8222-222222222222/continue-po', async route=>{continuations++;submittedNote=route.request().postData()||'';await heldPO;
    const form=new URLSearchParams(submittedNote);
    if(form.get('note')===conflictedNote){
      conflictedID=form.get('id');
      await route.fulfill({status:409,body:'PO continuation is unavailable.'});
      return;
    }
    if(form.get('note')===restoreNote){
      restorationRequestIDs.push(form.get('id'));
      if(restorationRequestIDs.length===1){
        await route.abort();
        return;
      }
      await route.fulfill({status:202,headers:{'X-Agent-Chat-Continuation':'saved-backlog-restored'},body:'Saved backlog scheduling restored.'});
      return;
    }
    await route.fulfill({status:202,body:'PO continuation queued.'});});
  let holdForm='';
  await page.route('**/api/tasks/22222222-2222-4222-8222-222222222222/resolve-hold', route=>{holdForm=route.request().postData()||'';return route.fulfill({status:202,body:'Hold decision queued for the project owner.'});});
  let workspacePath='';
  await page.route('**/api/projects/sample/workspace', route=>{workspacePath=new URLSearchParams(route.request().postData()||'').get('path')||'';return route.fulfill({status:workspacePath==='relative'?400:200,body:''});});
  await page.goto(serviceURL);
  await page.locator('[data-project="sample"]').click();
  const panel=page.getByLabel('Sample activity');
  await expect(page.locator('[data-message-id="m1"]')).toHaveClass(/operator-mention/);
  await expect(page.locator('[data-message-id="m2"]')).not.toHaveClass(/operator-mention/);
  await expect(page.locator('[data-message-id="m3"]')).not.toHaveClass(/operator-mention/);
  await expect(page.locator('[data-message-id="m4"]')).not.toHaveClass(/operator-mention/);
  await expect(page.locator('[data-message-id="m6"]')).toHaveClass(/operator-mention/);
  await expect(page.locator('[data-message-id="m7"]')).not.toHaveClass(/operator-mention/);

  await expect(panel.getByRole('heading',{name:'Team'})).toBeVisible();
  await expect(panel.locator('.pa-team li').filter({hasText:'Sample-PO'})).toContainText('Starting');
  await expect(page.getByText('PROJECT LEAD',{exact:true})).toHaveCount(0);
  await expect(page.getByText('Recent work',{exact:true})).toHaveCount(0);
  await panel.getByText('PO goal',{exact:false}).click();
  await expect(panel.getByText('Deliver the full goal')).toBeVisible();
  await panel.locator('[data-diagnostic="panel:work:sample"] > summary').click();
  await expect(panel.getByText('Deliver launch',{exact:true})).toHaveCount(1);
  await expect(panel.locator('.pa-work li').filter({hasText:'Deliver launch'})).toContainText('Starting');
  await panel.getByText('Details',{exact:true}).click();
  await expect(panel.getByText('Earlier run outcome unknown')).toBeVisible();
  await expect(panel.getByRole('button',{name:'Retry handoff'})).toHaveCount(0);
  await expect(panel.getByRole('button',{name:'Continue with PO'})).toHaveCount(0);
  const composer=page.getByLabel('Message Sample chat');
  await composer.fill('/cont');
  await expect(page.getByRole('listbox',{name:'Slash commands'}).getByRole('option')).toHaveCount(1);
  await composer.press('Enter');
  await expect(composer).toHaveValue('/continue ');
  await composer.fill('/continue Review the existing evidence');
  await composer.press('Enter');
  await expect.poll(()=>continuations).toBe(1);
  const submitted=new URLSearchParams(submittedNote);
  expect(submitted.get('id')).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  expect(submitted.get('note')).toBe('Review the existing evidence');
  releasePO();
  await expect(page.getByRole('status').filter({hasText:'PO continuation queued.'})).toBeVisible();
  const conflictedCommand=`/continue ${conflictedNote}`;
  await composer.fill(conflictedCommand);
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'This task is no longer eligible.'})).toBeVisible();
  await expect(composer).toHaveValue(conflictedCommand);
  expect(continuations).toBe(2);
  const restoreCommand=`/continue 22222222-2222-4222-8222-222222222222 ${restoreNote}`;
  await composer.fill(restoreCommand);
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'Could not confirm the request.'})).toBeVisible();
  await page.reload();
  await page.locator('[data-project="sample"]').click();
  await composer.fill(`${restoreCommand} changed`);
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'Retry its original instruction.'})).toBeVisible();
  expect(continuations).toBe(3);
  await composer.fill(restoreCommand);
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'Saved backlog scheduling restored.'})).toBeVisible();
  await expect(page.getByRole('status').filter({hasText:'PO continuation queued.'})).toHaveCount(0);
  expect(restorationRequestIDs).toEqual([restorationRequestIDs[0],restorationRequestIDs[0]]);
  expect(restorationRequestIDs[0]).not.toBe(conflictedID);
  await composer.fill(restoreCommand);
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'No matching eligible task.'})).toBeVisible();
  expect(continuations).toBe(4);
  await composer.fill('/retry-handoff ');
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'This legacy handoff command is retired.'})).toBeVisible();
  expect(retries).toBe(0);
  await composer.fill('/work');
  await expect(page.getByRole('listbox',{name:'Slash commands'}).getByRole('option')).toContainText('/workspace');
  await composer.press('Tab');
  await expect(composer).toHaveValue('/workspace ');
  await composer.fill('/workspace relative');
  await composer.press('Enter');
  await expect(page.getByRole('status').filter({hasText:'Enter an absolute path'})).toBeVisible();
  await expect(composer).toHaveValue('/workspace relative');
  await composer.fill('/workspace /tmp/My Project');
  await composer.press('Enter');
  await expect.poll(()=>workspacePath).toBe('/tmp/My Project');
  const workspaceReceipt=page.getByRole('status').filter({hasText:'Project workspace updated.'});
  await expect(workspaceReceipt).toBeVisible();
  await expect(workspaceReceipt).toHaveCount(0,{timeout:8000});
  await composer.fill('/resolve');
  await expect(page.getByRole('listbox',{name:'Slash commands'}).getByRole('option')).toContainText('/resolve-hold');
  await composer.press('Tab');
  await composer.fill('/resolve-hold 22222222-2222-4222-8222-222222222222 Continue within the existing stop');
  await composer.press('Enter');
  await expect.poll(()=>holdForm).not.toBe('');
  const hold=new URLSearchParams(holdForm);
  expect(hold.get('project')).toBe('sample');
  expect(hold.get('note')).toBe('Continue within the existing stop');
  expect(hold.get('id')).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  await expect(page.getByRole('status').filter({hasText:'Hold decision queued privately'})).toBeVisible();

  await page.getByRole('link',{name:/Root conversation/}).click();
  await expect(page.locator('[data-message-id="m5"]')).not.toHaveClass(/operator-mention/);
});

test('agent status uses the latest settled run while retaining earlier uncertainty', async ({page, serviceURL}) => {
  const state = `{"projects":[],"agents":[{"id":"root","name":"Root","role":"root","project_id":"","status":"idle","model":"test"}],"tasks":[],"jobs":[{"id":"old","agent_id":"root","status":"uncertain","diagnostic":"Earlier outcome unknown"},{"id":"new","agent_id":"root","status":"completed"}],"messages":[]}`;
  await page.route('**/api/state', route => route.fulfill({status:200,contentType:'application/json',body:state}));
  await page.goto(serviceURL);
  await expect(page.locator('.composer-heading')).toContainText('Idle');
  await expect(page.locator('.composer-heading')).not.toContainText('Blocked · uncertain');
});

test('work panel distinguishes superseded attempts from current uncertainty', async ({page, serviceURL}) => {
  const state = `{"projects":[{"id":"atlas","name":"Atlas","status":"running","po_id":"po"}],"agents":[{"id":"root","name":"Root","role":"root","project_id":"","status":"idle"},{"id":"po","name":"PO","role":"po","project_id":"atlas","status":"idle"}],"tasks":[{"id":"old-task","project_id":"atlas","title":"Finished review","status":"completed","owner_id":"po"},{"id":"blocked-task","project_id":"atlas","title":"Blocked passage","status":"blocked","owner_id":"po"}],"jobs":[{"id":"old","agent_id":"po","project_id":"atlas","task_id":"old-task","status":"uncertain","diagnostic":"Earlier provider outcome unknown","superseded":true},{"id":"done","agent_id":"po","project_id":"atlas","task_id":"old-task","status":"completed"},{"id":"blocked","agent_id":"po","project_id":"atlas","task_id":"blocked-task","status":"uncertain","diagnostic":"Current outcome unknown"}],"messages":[]}`;
  await page.route('**/api/state', route=>route.fulfill({status:200,contentType:'application/json',body:state}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
  const panel=page.getByLabel('Atlas activity');
  await panel.locator('[data-diagnostic="panel:work:atlas"] > summary').click();
  const finished=panel.locator('.pa-work li').filter({hasText:'Finished review'});
  const blocked=panel.locator('.pa-work li').filter({hasText:'Blocked passage'});
  await expect(finished).toContainText('completed');
  await expect(finished).not.toContainText('Ask Root');
  const history=finished.locator('details.task-history');
  await expect(history).not.toHaveAttribute('open');
  await history.locator('summary').click();
  await expect(history).toContainText('Earlier provider outcome unknown');
  await expect(history).toContainText('Previous effects remain unknown');
  await expect(blocked).toContainText('Needs attention');
  await expect(blocked).toContainText('Ask Root to check');
  await blocked.getByText('Details',{exact:true}).click();
  await expect(blocked).toContainText('Current outcome unknown');
});

test('work panel shows fenced batch reviews without exposing ordinary queue diagnostics', async ({page, serviceURL}) => {
  const task=(id,title)=>({id,title,project_id:'atlas',status:'review',owner_id:'po'});
  const job=(id,task_id,fields)=>({id,task_id,agent_id:'po',project_id:'atlas',kind:'review',status:'pending',...fields});
  const incomplete='Batched review needs reconciliation; ask Root before retrying.';
  const unknown='Batched review outcome uncertain; ask Root for reconciliation before retrying.';
  const state={
    projects:[{id:'atlas',name:'Atlas',status:'running',po_id:'po'}],
    agents:[{id:'root',name:'Root',role:'root',project_id:'',status:'idle'},{id:'po',name:'PO',role:'po',project_id:'atlas',status:'idle'}],
    tasks:[task('fenced','Fenced child'),...['a','b','c'].map(id=>task(id,id)),task('unknown','Uncertain batch child'),task('waiting','Ordinary queued child')],
    jobs:[
      job('member','fenced',{diagnostic:incomplete}),
      job('leader','fenced',{kind:'po_review_batch',status:'completed'}),
      job('uncertain-member','unknown',{diagnostic:unknown}),
      job('ordinary','waiting',{diagnostic:'Ordinary queue attempt diagnostic'}),
    ],messages:[],
  };
  await page.route('**/api/state', route=>route.fulfill({json:state}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
  const panel=page.getByLabel('Atlas activity');
  await panel.locator('[data-diagnostic="panel:work:atlas"] > summary').click();
  const fenced=panel.locator('.pa-work li').filter({hasText:'Fenced child'});
  await expect(fenced).toContainText('Needs attention');
  await expect(fenced.getByText(incomplete,{exact:true})).toBeVisible();
  const uncertain=panel.locator('.pa-work li').filter({hasText:'Uncertain batch child'});
  await expect(uncertain).toContainText('Needs attention');
  await expect(uncertain.getByText(unknown,{exact:true})).toBeVisible();
  const queued=panel.locator('.pa-work li').filter({hasText:'Ordinary queued child'});
  await expect(queued).toContainText('Queued');
  await expect(queued.locator('.task-diagnostic')).toHaveCount(0);
});

test('team panel shows configured model IDs when available', async ({page, serviceURL}) => {
  const state = `{"projects":[{"id":"atlas","name":"Atlas","status":"running","po_id":"po"}],"agents":[{"id":"root","name":"Root","role":"root","project_id":"","status":"idle","model":"gpt-6.2-sol"},{"id":"po","name":"Atlas-PO","role":"po","project_id":"atlas","status":"idle","model":"gpt-6.1-terra"},{"id":"worker","name":"Builder","role":"worker","project_id":"atlas","status":"idle","model":"gpt-6.2-sol"},{"id":"missing","name":"Helper","role":"worker","project_id":"atlas","status":"idle"}],"tasks":[],"jobs":[],"messages":[]}`;
  await page.route('**/api/state', route=>route.fulfill({status:200,contentType:'application/json',body:state}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
  const team=page.getByLabel('Atlas activity').locator('.pa-team');
  await expect(team.locator('li').filter({hasText:'Root'}).locator('.pa-model')).toHaveText('gpt-6.2-sol');
  await expect(team.locator('li').filter({hasText:'Atlas-PO'}).locator('.pa-model')).toHaveText('gpt-6.1-terra');
  await expect(team.locator('li').filter({hasText:'Builder'}).locator('.pa-model')).toHaveText('gpt-6.2-sol');
  await expect(team.locator('li').filter({hasText:'Helper'}).locator('.pa-model')).toHaveCount(0);
});
