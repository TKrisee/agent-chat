import { test, expect } from './fixture.js';

const MiB = 1024 * 1024;
const project = {id:'atlas',name:'Atlas',status:'running',po_id:'po'};
const agents = [
  {id:'root',name:'Root',role:'root',project_id:'',status:'idle'},
  {id:'po',name:'Project Owner',role:'po',project_id:'atlas',status:'idle'},
  {id:'worker',name:'Build Worker',role:'worker',project_id:'atlas',status:'idle'},
];

async function openProject(page, serviceURL, state) {
  await page.route('**/api/state', route => route.fulfill({
    json:{projects:[project],agents,tasks:[],jobs:[],messages:[],approvals:[],...state()},
  }));
  await page.goto(serviceURL);
  await page.locator('[data-project="atlas"]').click();
}

test('workspace budget is off by default and can be saved and cleared for the project', async ({page,serviceURL}) => {
  let limit = 0;
  const changes = [];
  await page.route('**/api/projects/atlas/workspace-budget', route => {
    expect(route.request().method()).toBe('POST');
    const form = new URLSearchParams(route.request().postData() || '');
    changes.push(form.get('limit_mib'));
    limit = Number(form.get('limit_mib'));
    return route.fulfill({status:204});
  });
  await openProject(page,serviceURL,()=>limit?{projects:[{...project,workspace_budget_mib:limit}]}:{});
  const budget = page.locator('[data-diagnostic="panel:storage:atlas"]');
  await expect(budget.locator('summary')).toContainText('Off');
  await budget.locator('summary').click();
  const input = budget.getByRole('spinbutton',{name:'Workspace budget (MiB)'});
  await expect(input).toHaveValue('');
  await expect(input).toHaveAccessibleDescription(/Applies to newly started runs in exclusive managed workspaces/);
  await input.fill('512');
  await budget.getByRole('button',{name:'Save',exact:true}).click();
  await expect(budget.locator('summary')).toContainText('512 MiB');
  await expect(budget.getByRole('status')).toHaveText('Budget saved.');
  await input.fill('');
  await budget.getByRole('button',{name:'Save',exact:true}).click();
  await expect(budget.locator('summary')).toContainText('Off');
  await expect(budget.getByRole('status')).toHaveText('Budget turned off.');
  expect(changes).toEqual(['512','0']);
});

test('work keeps an older overage visible with the exact job and relative changed file', async ({page,serviceURL}) => {
  const limitedTask = {id:'storage-task',project_id:'atlas',owner_id:'worker',status:'blocked',title:'Build the asset index'};
  const tasks = [limitedTask,...Array.from({length:5},(_,i)=>({...limitedTask,id:'recent-'+i,status:'completed',title:'Recent task '+i}))];
  const job = {id:'storage-run-1',agent_id:'worker',project_id:'atlas',task_id:limitedTask.id,kind:'work',status:'uncertain',
    workspace_storage:{workspace:'/tmp/atlas/storage-run-1',baseline_bytes:16*MiB,total_bytes:192*MiB,limited:true,complete:false,changed:[{path:'build/<out>.bin',size_bytes:128*MiB}]}};
  await openProject(page,serviceURL,()=>({tasks,jobs:[job]}));
  const work = page.locator('[data-diagnostic="panel:work:atlas"]');
  await expect(work.locator(':scope > summary')).toContainText('1 needs cleanup');
  await work.locator(':scope > summary').click();
  const task = work.locator('.pa-work > li').filter({hasText:limitedTask.title});
  const report = task.locator('[data-diagnostic="workspace-job:storage-run-1"]');
  await expect(report.locator('summary')).toContainText('192 MiB');
  await expect(report.locator('summary')).toContainText('Cleanup needed');
  await report.locator('summary').click();
  await expect(report).toContainText('Build Worker · Job storage-run-1');
  await expect(report).toContainText('/tmp/atlas/storage-run-1');
  await expect(report).toContainText('Baseline 16 MiB · Sampled logical sizes · Observation incomplete');
  await expect(report.locator('.pa-storage-files li')).toContainText('build/<out>.bin 128 MiB');
});
