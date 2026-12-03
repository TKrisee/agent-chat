import { test, expect } from './fixture.js';

test('Debug scopes history, loads old jobs on demand, and leaves chats alone', async ({page, serviceURL}) => {
  const commands = [];
  const lists = [];
  const reads = [];
  const rootMessage = {
    id:'root-unread',room_id:'dm:operator:root',sender:'root',recipient:'operator',
    role:'root',text:'Unread Root report',at:'2026-01-01T10:00:00Z',
  };
  await page.route('**/api/state', route => route.fulfill({json:{
    projects:[
      {id:'atlas',name:'Atlas',status:'running',po_id:'atlas-po'},
      {id:'beacon',name:'Beacon',status:'running',po_id:'beacon-po'},
    ],
    agents:[
      {id:'root',name:'Root',role:'root',project_id:'',status:'idle'},
      {id:'atlas-po',name:'Atlas PO',role:'po',project_id:'atlas',status:'idle'},
      {id:'beacon-po',name:'Beacon PO',role:'po',project_id:'beacon',status:'idle'},
    ],
    jobs:[],tasks:[],messages:[rootMessage],approvals:[],
  }}));
  await page.route('**/api/messages/read', route => {
    reads.push(route.request().postData());
    return route.fulfill({json:{}});
  });
  const fixtures = {
    '::root': [{id:'root-job',kind:'operator_message',status:'completed',enqueued_at:1700000000000}],
    'atlas::atlas-po': [{id:'atlas-job',kind:'assignment',status:'completed',enqueued_at:1700000000000}],
    'beacon::beacon-po': [{id:'beacon-job',kind:'assignment',status:'completed',enqueued_at:1700000000000}],
  };
  await page.route('**/api/debug/command-jobs?*', route => {
    const query=new URL(route.request().url()).searchParams;
    const project=query.get('project_id');
    const agent=query.get('agent_id');
    const before=query.get('before');
    lists.push([project,agent,before]);
    if(!agent)return route.fulfill({json:{agents:[{id:'root',name:'Root'},...(project?[{id:`${project}-po`,name:project==='atlas'?'Atlas PO':'Beacon PO'}]:[])]}});
    if(before)return route.fulfill({json:{jobs:[{id:'older-offscreen',kind:'review',status:'completed',enqueued_at:1}]}});
    return route.fulfill({json:{jobs:fixtures[`${project}::${agent}`]||[],...(project==='atlas' && agent==='atlas-po'?{next_before:'10'}:{})}});
  });
  const display = '<img src=x onerror=alert(1)> [command details withheld]';
  await page.route('**/api/jobs/*/timing', route => {
    const id = route.request().url().split('/').at(-2);
    commands.push(id);
    return route.fulfill({json:{commands:id==='older-offscreen' ? [{
      attempt:2,command:display,status:'completed',started_at:null,ended_at:1700000000000,exit_code:0,
    }] : []}});
  });

  await page.goto(`${serviceURL}/debug`);
  await expect(page.getByRole('heading',{name:'Debug',exact:true})).toBeVisible();
  await expect(page.getByRole('link',{name:'Debug',exact:true})).toHaveAttribute('aria-current','page');
  await expect(page.locator('[data-command-job="root-job"]')).toBeVisible();
  await expect.poll(()=>commands).toEqual(['root-job']);
  expect(reads).toEqual([]);
  await page.getByRole('combobox',{name:'Project',exact:true}).selectOption('atlas');
  await page.getByRole('combobox',{name:'Agent',exact:true}).selectOption('atlas-po');
  await expect(page.locator('[data-command-job="atlas-job"]')).toBeVisible();
  await expect(page.locator('[data-command-job="root-job"]')).toHaveCount(0);
  await page.getByRole('button',{name:'Load older jobs'}).click();
  await page.locator('[data-command-job="older-offscreen"] > summary').click();
  await expect(page.locator('.debug-job code')).toHaveText(display);
  await expect(page.locator('.debug-job img')).toHaveCount(0);
  await expect(page.locator('[data-command-job=older-offscreen]')).toContainText('Attempt 2 · Completed');
  expect(commands).toEqual(['root-job','atlas-job','older-offscreen']);
  expect(lists).toContainEqual(['atlas','atlas-po','10']);
  await page.getByRole('combobox',{name:'Project',exact:true}).selectOption('beacon');
  await page.getByRole('combobox',{name:'Agent',exact:true}).selectOption('beacon-po');
  await expect(page.locator('[data-command-job="beacon-job"]')).toBeVisible();
  await expect(page.locator('[data-command-job="older-offscreen"]')).toHaveCount(0);
  expect(reads).toEqual([]);

  await page.getByRole('link',{name:/Root conversation/}).click();
  await expect(page.getByRole('heading',{name:'Command history',exact:true})).toHaveCount(0);
  await page.locator('#message').fill('Unsent Root draft');
  await page.getByRole('link',{name:'Debug',exact:true}).click();
  await expect(page.locator('#message')).toHaveCount(0);
  await page.getByRole('link',{name:/Root conversation/}).click();
  await expect(page.locator('#message')).toHaveValue('Unsent Root draft');

  await page.locator('[data-project="atlas"]').click();
  await expect(page.getByRole('heading',{name:'Command history',exact:true})).toHaveCount(0);
  await page.locator('[data-agent="atlas-po"]').click();
  await expect(page.getByRole('heading',{name:'Command history',exact:true})).toHaveCount(0);
});
