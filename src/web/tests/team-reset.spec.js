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
  await expect(archive.locator('[data-agent="old-worker"]')).not.toBeVisible();
  await archive.locator('summary').click();
  await archive.locator('[data-agent="old-worker"]').click();
  await expect(page.getByRole('region',{name:'Conversation with Previous worker'}).getByText('Archived chat evidence',{exact:true})).toBeVisible();
  await expect(page.locator('#composer')).not.toBeVisible();
});
