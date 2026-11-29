import { test, expect } from './fixture.js';

test('retired team chats remain readable outside the active roster', async ({page,serviceURL}) => {
  const state = {
    projects:[{id:'atlas',name:'Atlas',status:'stopped',po_id:'new-po'}],
    agents:[
      {id:'root',name:'Root',role:'root',project_id:'',status:'idle'},
      {id:'new-po',name:'Current PO',role:'po',project_id:'atlas',status:'stopped'},
      {id:'old-worker',name:'Previous worker',role:'worker',project_id:'atlas',status:'retired',retired:true},
    ],
    tasks:[{id:'old-task',title:'Previous work',project_id:'atlas',status:'blocked',owner_id:'old-worker',retired:true}],
    jobs:[{id:'old-job',kind:'work',project_id:'atlas',task_id:'old-task',agent_id:'old-worker',status:'uncertain',diagnostic:'Original outcome unknown',retired:true}],approvals:[],
    messages:[{id:'history',room_id:'dm:old-worker:operator',sender:'old-worker',recipient:'operator',role:'worker',text:'Archived chat evidence',at:'2026-01-01T00:00:00Z'}],
  };
  await page.route('**/api/state',route=>route.fulfill({json:state}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
  const panel = page.getByLabel('Atlas activity');
  await expect(panel.locator('.pa-team')).toContainText('Current PO');
  await expect(panel.locator('.pa-team')).not.toContainText('Previous worker');
  const currentWork = panel.locator('[data-diagnostic="panel:work:atlas"]');
  await currentWork.locator(':scope > summary').click();
  await expect(currentWork.getByText('Previous work')).toHaveCount(0);
  const archive = page.locator('[data-diagnostic="retired-team:atlas"]');
  const disclosure = archive.locator('summary');
  const previousWorker = archive.locator('[data-agent="old-worker"]');
  const currentAgent = page.locator('.project-agents [data-agent="new-po"]');
  await expect(disclosure).toHaveAccessibleName('Archived agents 1');
  await expect(previousWorker).not.toBeVisible();
  const restingBackground = await currentAgent.evaluate(row=>getComputedStyle(row).backgroundColor);
  await disclosure.hover();
  const hoverBackground = await disclosure.evaluate(row=>getComputedStyle(row).backgroundColor);
  await currentAgent.hover();
  await expect(currentAgent).toHaveCSS('background-color',hoverBackground);
  expect(hoverBackground).not.toBe(restingBackground);
  // Reproduce a resize render occurring before the native close event is delivered.
  await archive.evaluate(details=>details.addEventListener('toggle',event=>{
    if(details.open)details.dataset.testOpenDelivered='true';
    else event.stopImmediatePropagation();
  },true));
  await disclosure.focus();
  await disclosure.press('Enter');
  await expect(archive).toHaveAttribute('data-test-open-delivered','true');
  await expect(previousWorker).toBeVisible();
  await disclosure.press('Space');
  await expect(previousWorker).not.toBeVisible();

  await page.setViewportSize({width:390,height:620});
  await page.getByRole('button',{name:'Expand conversations'}).click();
  await expect(disclosure).toBeVisible();
  await expect(previousWorker).not.toBeVisible();
  await disclosure.click();
  await previousWorker.hover();
  await expect(previousWorker).toHaveCSS('background-color',hoverBackground);
  await previousWorker.click();
  await expect(page.getByRole('region',{name:'Conversation with Previous worker'}).getByText('Archived chat evidence',{exact:true})).toBeVisible();
  await expect(page.locator('#composer')).not.toBeVisible();
});

test('an open project moves retired agents out of both active rosters when the feed advances', async ({page,serviceURL}) => {
  const initialProject={id:'atlas',name:'Atlas',status:'running',po_id:'old-po'};
  const oldPO={id:'old-po',name:'Previous PO',role:'po',project_id:'atlas',status:'busy'};
  const oldWorker={id:'old-worker',name:'Previous worker',role:'worker',project_id:'atlas',status:'idle'};
  let resetReady=false, snapshots=0, sends=0;
  await page.route('**/api/state',route=>{
    snapshots++;
    return route.fulfill({json:{
      cursor:'before-reset',projects:[initialProject],agents:[oldPO,oldWorker],tasks:[],jobs:[],approvals:[],
      messages:[{id:'history',room_id:'dm:old-worker:operator',sender:'old-worker',recipient:'operator',role:'worker',text:'Saved before reset',at:'2026-01-01T00:00:00Z'}],
    }});
  });
  await page.route('**/api/state/changes?*',route=>{
    const after=new URL(route.request().url()).searchParams.get('after');
    if(!resetReady || after!=='before-reset')return route.fulfill({json:{cursor:after}});
    return route.fulfill({json:{
      cursor:'after-reset',projects:[{...initialProject,po_id:'new-po'}],
      agents:[{...oldWorker,status:'retired'},
        {...oldPO,id:'new-po',name:'Current PO',status:'idle'},
        {...oldWorker,id:'new-worker',name:'Current worker',parent_id:'new-po'}],
    }});
  });
  await page.route('**/api/messages/upload',route=>{sends++;return route.fulfill({status:400});});
  await page.goto(serviceURL+'/atlas');

  const sidebar=page.locator('.project-agents');
  const team=page.getByLabel('Atlas activity').locator('.pa-team');
  const composer=page.locator('#message');
  const mentions=page.getByRole('listbox',{name:'Choose a project agent'});
  await expect(sidebar.locator(':scope > [data-agent="old-po"]')).toBeVisible();
  await expect(team).toContainText('Previous worker');
  await composer.pressSequentially('@Previous worker');
  await mentions.getByRole('option',{name:/Mention Previous worker/}).click();

  resetReady=true;
  const archive=sidebar.locator('[data-diagnostic="retired-team:atlas"]');
  await expect(archive.locator('summary')).toHaveAccessibleName('Archived agents 2',{timeout:12000});
  await expect(sidebar.locator('.agent-count')).toContainText('2 agents');
  await expect(sidebar.locator(':scope > [data-agent]')).toHaveCount(2);
  await expect(archive.locator('[data-agent="old-po"]')).not.toBeVisible();
  await expect(archive.locator('[data-agent="old-worker"]')).not.toBeVisible();
  await expect(team).toContainText('Current PO');
  await expect(team).toContainText('Current worker');
  await expect(team).not.toContainText('Previous');
  await expect(page.getByLabel('Atlas activity').getByText(/Archived agents/)).toHaveCount(0);

  await composer.press('Enter');
  await expect(page.getByText('A selected mention is no longer valid. Remove it and choose the agent again.')).toBeVisible();
  expect(sends).toBe(0);
  await composer.fill('');
  await composer.pressSequentially('@');
  await expect(mentions.getByRole('option')).toHaveCount(2);
  await expect(mentions.getByRole('option',{name:/Mention Previous/})).toHaveCount(0);
  await composer.press('Escape');

  await archive.locator('summary').click();
  await archive.locator('[data-agent="old-worker"]').click();
  await expect(page.getByRole('region',{name:'Conversation with Previous worker'}).getByText('Saved before reset',{exact:true})).toBeVisible();
  await expect(page.locator('#composer')).not.toBeVisible();
  expect(snapshots).toBe(1);
});
