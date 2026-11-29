import { test, expect } from './fixture.js';

test('reloads once only after the expected update is committed and healthy', async ({page, serviceURL}) => {
  test.setTimeout(120000);
  let phase='available', polls=0, navigations=0, healthFails=0;
  await page.route('**/api/update**', async route => {
    const path=new URL(route.request().url()).pathname;
    if(path.endsWith('/download')) {phase='ready';return route.fulfill({status:202,headers:{'X-AgentChat-Update-Available':'true','X-AgentChat-Update-Current':'1.0.0','X-AgentChat-Update-Version':'2.0.0','X-AgentChat-Update-State':'downloading'}});}
    if(path.endsWith('/apply')) {phase='draining';return route.fulfill({status:202,headers:{'X-AgentChat-Update-Available':'true','X-AgentChat-Update-Current':'1.0.0','X-AgentChat-Update-Version':'2.0.0','X-AgentChat-Update-State':'draining'}});}
    polls++;
    if(phase==='offline')return route.abort();
    const current=phase==='trial'||phase==='unhealthy'||phase==='healthy'?'2.0.0':'1.0.0';
    const state=phase==='available'?'available':phase==='ready'?'ready':phase==='draining'?'draining':'idle';
    const committed=phase==='trial'?'false':'true';
    return route.fulfill({status:200,headers:{'X-AgentChat-Update-Available':'true','X-AgentChat-Update-Current':current,'X-AgentChat-Update-Version':'2.0.0','X-AgentChat-Update-State':state,'X-AgentChat-Update-Committed':committed}});
  });
  await page.route('**/api/state', route => {
    if(phase==='unhealthy'){healthFails++;return route.fulfill({status:503,body:'not ready'});}
    return route.continue();
  });
  await page.route('**/api/usage', route => route.fulfill({status:200,headers:{
    'X-AgentChat-Usage-State':'known','X-AgentChat-Weekly-Remaining':'53',
    'X-AgentChat-Guard-Enabled':'false','X-AgentChat-Guard-Warn':'40','X-AgentChat-Guard-Reserve':'30',
  }}));
  const first=await page.goto(serviceURL);
  expect(first.headers()['cache-control']).toBe('no-store');
  page.on('domcontentloaded',()=>navigations++);
  await page.getByRole('link',{name:'Settings',exact:true}).click();
  await page.getByRole('tab',{name:'Updates'}).click();
  await page.getByRole('button',{name:'Download',exact:true}).click();
  await page.getByRole('button',{name:'Restart to update'}).waitFor({timeout:15000});
  expect(navigations).toBe(0);
  await page.getByRole('button',{name:'Restart to update'}).click();
  const pollOnce=async()=>{const before=polls;await expect.poll(()=>polls,{timeout:12000}).toBeGreaterThan(before);};
  await expect(page.locator('#update-panel')).toContainText('Waiting for active work');
  await page.evaluate(()=>{window.__realDateNow=Date.now;Date.now=()=>window.__realDateNow()+180000;});
  await pollOnce(); await expect(page.locator('#update-panel')).toContainText('Waiting for active work'); expect(navigations).toBe(0);
  await page.evaluate(()=>{Date.now=window.__realDateNow;});
  phase='old';
  await pollOnce(); expect(navigations).toBe(0); // Old server remains.
  phase='offline'; await pollOnce(); expect(navigations).toBe(0);
  phase='trial'; await pollOnce(); expect(navigations).toBe(0); // New version before launcher commit.
  phase='old'; await pollOnce(); expect(navigations).toBe(0); // Rollback.
  phase='unhealthy'; await pollOnce(); await expect.poll(()=>healthFails,{timeout:12000}).toBeGreaterThan(0); expect(navigations).toBe(0);
  await page.getByRole('link',{name:/Root conversation/}).click();
  const composer=page.getByLabel('Message Root');
  await composer.fill('Unsent draft');
  await page.locator('#file-input').setInputFiles({name:'draft.txt',mimeType:'text/plain',buffer:Buffer.from('unsent')});
  await expect(page.getByLabel('Attachments').getByText('draft.txt')).toBeVisible();
  phase='healthy';
  await expect(page.locator('#update-panel')).toContainText('Update ready. Finish or clear drafts to reload.',{timeout:15000});
  // Simulate returning after the normal wait budget; a committed target must still win.
  await page.evaluate(()=>{const realNow=Date.now;Date.now=()=>realNow()+180000;});
  expect(navigations).toBe(0);
  await expect(composer).toHaveValue('Unsent draft');
  await composer.fill('');
  await pollOnce();
  expect(navigations).toBe(0); // The in-memory attachment alone still defers reload.
  const weekly=page.getByRole('link',{name:'Codex weekly · 53% left, open settings'});
  const warning=page.getByLabel('Warn when remaining allowance is at or below');
  await weekly.click();
  await warning.fill('50');
  await page.getByRole('tab',{name:'Updates'}).click();
  await page.getByRole('link',{name:/Root conversation/}).click();
  await page.getByRole('button',{name:'Remove draft.txt'}).click();
  await pollOnce(); expect(navigations).toBe(0);
  await weekly.click();
  await expect(warning).toHaveValue('50');
  await warning.fill('40');
  await expect.poll(()=>navigations,{timeout:15000}).toBe(1);
  await pollOnce();
  expect(navigations).toBe(1);
});

test('a separate installer reloads an open tab after commit and after its drafts are cleared', async ({page,serviceURL}) => {
  test.setTimeout(60000);
  let version='1.0.0', committed=true, polls=0, reloads=0;
  await page.route('**/api/update',route=>{
    polls++;
    return route.fulfill({status:200,headers:{
      'X-AgentChat-Update-Available':'true',
      'X-AgentChat-Update-Current':version,
      'X-AgentChat-Update-State':'idle',
      'X-AgentChat-Update-Committed':String(committed),
    }});
  });
  await page.route('**/api/state',route=>route.fulfill({json:{
    approvals:[{id:'decision',status:'pending'}],
    messages:[{id:'approval-message',room_id:'dm:operator:root',sender:'root',recipient:'operator',role:'root',text:'Choose an outcome.',at:'2026-01-01T00:00:00Z',approval_id:'decision'}],
  }}));
  await page.goto(serviceURL+'/root');
  await expect.poll(()=>polls).toBeGreaterThan(0);
  page.on('domcontentloaded',()=>reloads++);
  const composer=page.getByLabel('Message Root');
  await composer.fill('Preserve this draft');
  const approvalNote=page.getByLabel('Optional note');
  await approvalNote.fill('Preserve this decision note');

  version='2.0.0';
  committed=false;
  const beforeTrial=polls;
  await expect.poll(()=>polls,{timeout:10000}).toBeGreaterThan(beforeTrial);
  expect(reloads).toBe(0);

  committed=true;
  await page.getByRole('link',{name:'Settings',exact:true}).click();
  await page.getByRole('tab',{name:'Updates'}).click();
  await expect(page.locator('#update-panel')).toContainText('Update ready. Finish or clear drafts to reload.',{timeout:12000});
  await page.getByRole('link',{name:/Root conversation/}).click();
  await expect(composer).toHaveValue('Preserve this draft');
  expect(reloads).toBe(0);
  await composer.fill('');
  const beforeNotePoll=polls;
  await expect.poll(()=>polls,{timeout:10000}).toBeGreaterThan(beforeNotePoll);
  await expect(approvalNote).toHaveValue('Preserve this decision note');
  expect(reloads).toBe(0);
  await approvalNote.fill('');
  await expect.poll(()=>reloads,{timeout:12000}).toBe(1);
  await expect(page).toHaveURL(serviceURL+'/root');
  await expect(composer).toBeVisible();
  const afterReload=polls;
  await expect.poll(()=>polls,{timeout:10000}).toBeGreaterThan(afterReload);
  expect(reloads).toBe(1);
});
