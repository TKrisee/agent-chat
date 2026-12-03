import { test, expect } from './fixture.js';

test('project activity distinguishes fulfillment by accepted reports from failures', async ({page, serviceURL}) => {
  const state = {
    projects: [{id:'atlas', name:'Atlas', status:'running', po_id:'po'}],
    agents: [{id:'po', name:'PO', role:'po', project_id:'atlas', status:'idle'}, {id:'worker', name:'Worker', role:'worker', project_id:'atlas', status:'idle'}],
    tasks: [
      {id:'settled', project_id:'atlas', title:'Original saved assignment', status:'completed', owner_id:'worker'},
      {id:'failed', project_id:'atlas', title:'Actual failed assignment', status:'completed', owner_id:'worker'},
    ],
    jobs: [
      {id:'fulfilled-job', agent_id:'worker', project_id:'atlas', task_id:'settled', kind:'work', status:'completed', diagnostic:'Satisfied by cited receipts.', saved_scope_fulfillment:{implementation_report_id:'implementation-report', validation_report_id:'validation-report'}},
      {id:'failed-job', agent_id:'worker', project_id:'atlas', task_id:'failed', kind:'work', status:'completed', diagnostic:'Result could not be applied.'},
    ],
    messages: [],
    approvals: [],
  };
  await page.route('**/api/state', route => route.fulfill({status:200, json:state}));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
  await page.locator('[data-diagnostic="panel:work:atlas"] > summary').click();
  const settled = page.locator('.project-activity li').filter({hasText:'Original saved assignment'});
  await expect(settled).toContainText('Satisfied via accepted reports');
  await expect(settled).not.toContainText('Failed');
  await settled.getByText('Original worker never started').click();
  await expect(settled.getByText('Implementation report implementation-report')).toBeVisible();
  await expect(settled.getByText('Validation report validation-report')).toBeVisible();
  await expect(page.locator('.project-activity li').filter({hasText:'Actual failed assignment'})).toContainText('Failed');
});
