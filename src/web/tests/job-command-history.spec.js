import { test, expect } from './fixture.js';

test('Root and taskless PO command history is lazy and renders only text', async ({page, serviceURL}) => {
  await page.route('**/api/state', route => route.fulfill({
    json: {
      projects: [{id:'atlas',name:'Atlas',status:'running',po_id:'po'}],
      agents: [
        {id:'root',name:'Root',role:'root',project_id:'',status:'idle'},
        {id:'po',name:'PO',role:'po',project_id:'atlas',status:'idle'},
      ],
      jobs: [
        {id:'root-job',agent_id:'root',project_id:'',kind:'operator_message',status:'completed'},
        {id:'po-job',agent_id:'po',project_id:'atlas',kind:'operator_message',status:'completed'},
        {id:'retired-job',agent_id:'po',project_id:'atlas',kind:'work',status:'completed',retired:true},
      ],
      tasks:[],messages:[],approvals:[],
    },
  }));
  const requested = [];
  const display = '<img src=x onerror=alert(1)>';
  await page.route('**/api/jobs/*/timing', route => {
    const id = route.request().url().split('/').at(-2);
    requested.push(id);
    return route.fulfill({json:{commands:id==='po-job' ? [{
      attempt:2,command:display,status:'completed',started_at:null,ended_at:1700000000000,exit_code:0,
    }] : []}});
  });
  await page.goto(serviceURL);
  const history=page.locator('.job-command-history');
  await history.getByText('Command history', {exact:true}).click();
  expect(requested).toEqual([]);
  await history.locator('[data-command-job="root-job"] > summary').click();
  await expect(history).toContainText('No commands observed for this job.');
  await page.locator('[data-project="atlas"]').click();
  await page.locator('[data-agent="po"]').click();
  await history.getByText('Command history', {exact:true}).click();
  expect(requested).toEqual(['root-job']);
  await expect(history.locator('[data-command-job="retired-job"]')).toHaveCount(0);
  await history.locator('[data-command-job="po-job"] > summary').click();
  await expect(history.locator('code')).toHaveText(display);
  await expect(history.locator('img')).toHaveCount(0);
  await expect(history).toContainText('Attempt 2 · Completed');
  await expect(history).toContainText('Exit code 0');
});
