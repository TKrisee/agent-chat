import {test, expect} from './fixture.js';

const root = {id:'root',name:'Root',role:'root',project_id:'',status:'idle',model:'test'};
const atlas = {id:'atlas',name:'Atlas',status:'active',po_id:'po-atlas'};
const Q1 = '11111111-1111-4111-8111-111111111111';
const Q2 = '22222222-2222-4222-8222-222222222222';
const Q3 = '33333333-3333-4333-8333-333333333333';
const single = {mode:'single',options:[{id:'pg',label:'Postgres'},{id:'sqlite',label:'SQLite'},{id:'none',label:'Keep files'}],min_selections:1,max_selections:1};
const multiple = {mode:'multiple',options:[{id:'a',label:'Alpha'},{id:'b',label:'Beta'},{id:'c',label:'Gamma'},{id:'d',label:'Delta'}],min_selections:2,max_selections:3};
const rootMessage = (id, text, extra={}) => ({id,room_id:'dm:operator:root',sender:'root',recipient:'operator',role:'root',text,at:'2026-01-01T00:00:01Z',...extra});
const question = (id, title, choice, extra={}) => ({message_id:id,project_id:'atlas',task_id:'',sender:'root',title,body:'',...(choice?{choice}:{}),...extra});

// Serves /api/state and /api/product-questions from mutable test data.
async function stub(page, data) {
 const counts = {state:0, questions:0};
 await page.route('**/api/state', route => {counts.state++;return route.fulfill({json:{projects:[atlas],agents:[root],tasks:[],jobs:[],approvals:data.approvals||[],messages:data.messages||[]}});});
 await page.route('**/api/product-questions', route => {counts.questions++;return route.fulfill({json:data.questions||[]});});
 return counts;
}
const panel = page => page.locator('section.decision-panel');
const card = (page, id) => page.locator(`[data-card="question:${id}"]`);

test('single choice works by keyboard and shows the canonical answer', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)], messages:[rootMessage(Q1,'Which database should Atlas use?',{choice:single})]};
 await stub(page, data);
 const bodies = [];
 await page.route(`**/api/messages/${Q1}/choose`, route => {
  bodies.push(route.request().postData());
  data.questions = [];
  return route.fulfill({json:{id:Q1,answer_id:'answer-1',choice:{...single,selected_ids:['sqlite']}}});
 });
 await page.goto(serviceURL+'/root');
 const group = panel(page).getByRole('group',{name:/Pick a database/});
 await expect(group).toBeVisible();
 await expect(page.locator('#work-toggle .decision-badge')).toContainText('1');
 await expect(page.locator(`[data-message-id="${Q1}"] .choice-summary`)).toContainText('Postgres · SQLite · Keep files');
 await group.getByRole('radio',{name:'Postgres'}).focus();
 await page.keyboard.press('ArrowDown');
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeChecked();
 await page.keyboard.press('Tab');
 await expect(group.getByLabel('Comment (optional)')).toBeFocused();
 await page.keyboard.press('Tab');
 await expect(panel(page).getByRole('button',{name:'Submit answer'})).toBeFocused();
 await page.keyboard.press('Enter');
 await expect(card(page,Q1)).toContainText('Answered: SQLite');
 await expect(page.locator('#decision-live')).toHaveText('Answer recorded: SQLite.');
 expect(bodies).toEqual(['{"selected_ids":["sqlite"]}']);
 await expect(page.locator(`[data-message-id="${Q1}"] .choice-summary`)).toHaveText('Selected: SQLite');
 await expect(page.locator('#work-toggle .decision-badge')).toHaveCount(0);
});

test('multiple choice enforces min and max before submitting in option order', async ({page,serviceURL}) => {
 const data = {questions:[question(Q2,'Pick release targets',multiple)]};
 await stub(page, data);
 const bodies = [];
 await page.route(`**/api/messages/${Q2}/choose`, route => {bodies.push(route.request().postData());data.questions=[];return route.fulfill({json:{id:Q2,answer_id:'a2',choice:{...multiple,selected_ids:['a','c','d']}}});});
 await page.goto(serviceURL+'/root');
 const group = panel(page).getByRole('group',{name:/Pick release targets/});
 await expect(group).toContainText('Choose 2 to 3 options.');
 await group.getByRole('checkbox',{name:'Delta'}).check();
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q2).locator('.decision-error')).toHaveText('Choose 2 to 3 options.');
 expect(bodies).toEqual([]);
 await group.getByRole('checkbox',{name:'Alpha'}).check();
 await group.getByRole('checkbox',{name:'Gamma'}).check();
 await group.getByRole('checkbox',{name:'Beta'}).click();
 await expect(group.getByRole('checkbox',{name:'Beta'})).not.toBeChecked();
 await expect(page.locator('#decision-live')).toHaveText('You can choose at most 3 options.');
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q2)).toContainText('Answered: Alpha, Gamma, Delta');
 expect(bodies).toEqual(['{"selected_ids":["a","c","d"]}']);
});

test('approval from the panel shares the note and lock with the inline card', async ({page,serviceURL}) => {
 const id = 'approval-1';
 const data = {approvals:[{id,status:'pending',title:'Deploy to staging',body:'Ship build 42.',project_id:'atlas'}], messages:[rootMessage('m-approval','Approve the deploy?',{approval_id:id})]};
 await stub(page, data);
 let posts = 0, body = '', release;
 const wait = new Promise(resolve => {release = resolve;});
 await page.route(`**/api/approvals/${id}`, async route => {posts++;body=route.request().postData()||'';await wait;data.approvals=[{...data.approvals[0],status:'approved',decision_note:'Ship it'}];await route.fulfill({json:{id,status:'approved'}});});
 await page.goto(serviceURL+'/root');
 const panelCard = page.locator(`[data-card="approval:${id}"]`);
 await panelCard.getByLabel('Decision note (optional)').fill('Ship it');
 await expect(page.locator('[data-message-id="m-approval"]').getByLabel('Optional note')).toHaveValue('Ship it');
 // Click the panel and inline buttons in the same task: only one request may be sent.
 await page.evaluate(() => {
  document.querySelector('[data-panel-approval][data-decision="approved"]').click();
  document.querySelector('[data-message-id="m-approval"] [data-approval][data-decision="approved"]').click();
 });
 await expect(page.locator('[data-message-id="m-approval"]').getByRole('button',{name:'Deny'})).toBeDisabled();
 await expect(panelCard.getByRole('button',{name:'Deny'})).toBeDisabled();
 await panelCard.getByRole('button',{name:'Approve'}).click({force:true});
 expect(posts).toBe(1);
 expect(body).toBe('{"decision":"approved","note":"Ship it"}');
 release();
 await expect(page.locator('[data-message-id="m-approval"]').getByRole('status')).toContainText('Approved');
 await expect(panelCard).toHaveCount(0);
 expect(posts).toBe(1);
});

test('rejected approval shows the server text after refreshing state', async ({page,serviceURL}) => {
 const id = 'approval-2';
 const data = {approvals:[{id,status:'pending',title:'Rotate keys'}], messages:[]};
 const counts = await stub(page, data);
 await page.route(`**/api/approvals/${id}`, route => route.fulfill({status:409,contentType:'text/plain',body:'conflict: approval decision note already recorded'}));
 await page.goto(serviceURL+'/root');
 const panelCard = page.locator(`[data-card="approval:${id}"]`);
 await expect(panelCard).toBeVisible();
 const before = counts.state;
 await panelCard.getByRole('button',{name:'Deny'}).click();
 await expect(panelCard.locator('.decision-error')).toHaveText('conflict: approval decision note already recorded');
 expect(counts.state).toBeGreaterThan(before);
 await expect(panelCard.getByRole('button',{name:'Deny'})).toBeEnabled();
});

for (const [status, text] of [[400,'invalid: selection count must be 1'],[404,'absent: message is not a structured question']]) {
 test(`choose ${status} shows the plain server text and keeps the draft`, async ({page,serviceURL}) => {
  const data = {questions:[question(Q1,'Pick a database',single)]};
  await stub(page, data);
  let posts = 0;
  await page.route(`**/api/messages/${Q1}/choose`, route => {posts++;return route.fulfill({status,contentType:'text/plain',body:text});});
  await page.goto(serviceURL+'/root');
  await panel(page).getByRole('radio',{name:'Postgres'}).check();
  await panel(page).getByLabel('Comment (optional)').fill('Prefer managed');
  await panel(page).getByRole('button',{name:'Submit answer'}).click();
  await expect(card(page,Q1).locator('.decision-error')).toHaveText(text);
  await expect(page.locator('#decision-live')).toHaveText(text);
  await expect(panel(page).getByRole('radio',{name:'Postgres'})).toBeChecked();
  await expect(panel(page).getByLabel('Comment (optional)')).toHaveValue('Prefer managed');
  await expect(panel(page).getByRole('button',{name:'Submit answer'})).toBeEnabled();
  await expect(panel(page).getByRole('radio',{name:'SQLite'})).toBeEnabled();
  expect(posts).toBe(1);
 });
}

test('409 refetches and keeps a still-pending card with the server text', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 const counts = await stub(page, data);
 let fetchedAtConflict = 0;
 await page.route(`**/api/messages/${Q1}/choose`, route => {fetchedAtConflict = counts.questions;return route.fulfill({status:409,contentType:'text/plain',body:'conflict: a different selection is already settled'});});
 await page.goto(serviceURL+'/root');
 await panel(page).getByRole('radio',{name:'SQLite'}).check();
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1).locator('.decision-error')).toHaveText('conflict: a different selection is already settled');
 expect(counts.questions).toBeGreaterThan(fetchedAtConflict);
 await expect(panel(page).getByRole('radio',{name:'SQLite'})).toBeChecked();
});

test('409 then refetch without the card shows a neutral notice and clears the draft', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=[];return route.fulfill({status:409,contentType:'text/plain',body:'conflict: changed custody'});});
 await page.goto(serviceURL+'/root');
 await panel(page).getByRole('radio',{name:'SQLite'}).check();
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('This question is no longer pending.');
 await expect(card(page,Q1)).not.toContainText('Answered');
 await expect(card(page,Q1)).not.toContainText('changed custody');
 expect(await page.evaluate(id => sessionStorage.getItem('agent-chat.choice-draft:'+id), Q1)).toBeNull();
 await card(page,Q1).getByRole('button',{name:/Dismiss/}).click();
 await expect(panel(page).getByRole('heading',{name:'Waiting for you (0)'})).toBeVisible();
 await expect(panel(page)).toContainText('Nothing is waiting for you.');
});

test('network error refetches and a retry resends the identical frozen payload', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 await stub(page, data);
 const bodies = [];
 await page.route(`**/api/messages/${Q1}/choose`, route => {
  bodies.push(route.request().postData());
  if (bodies.length===1) return route.abort('failed');
  data.questions = [];
  return route.fulfill({json:{id:Q1,answer_id:'a1',choice:{...single,selected_ids:['pg']}}});
 });
 await page.goto(serviceURL+'/root');
 await panel(page).getByRole('radio',{name:'Postgres'}).check();
 await panel(page).getByLabel('Comment (optional)').fill('Managed only');
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1).locator('.decision-error')).toHaveText('Could not confirm the answer. Retry sends the same answer.');
 // The frozen answer cannot be edited mid-retry.
 await expect(panel(page).getByRole('radio',{name:'SQLite'})).toBeDisabled();
 await expect(panel(page).getByLabel('Comment (optional)')).toBeDisabled();
 await page.reload();
 await expect(panel(page).getByRole('button',{name:'Retry same answer'})).toBeVisible();
 await panel(page).getByRole('button',{name:'Retry same answer'}).click();
 await expect(card(page,Q1)).toContainText('Answered: Postgres');
 expect(bodies).toEqual(['{"selected_ids":["pg"],"note":"Managed only"}','{"selected_ids":["pg"],"note":"Managed only"}']);
});

test('network error then refetch without the card shows a neutral notice', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=[];return route.abort('failed');});
 await page.goto(serviceURL+'/root');
 await panel(page).getByRole('radio',{name:'Postgres'}).check();
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('This question is no longer pending.');
 await expect(card(page,Q1)).not.toContainText('Answered');
});

test('a draft survives reload and focus stays on the card across re-renders', async ({page,serviceURL}) => {
 const data = {questions:[question(Q2,'Pick release targets',multiple)], approvals:[]};
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 await panel(page).getByRole('checkbox',{name:'Beta'}).check();
 await panel(page).getByRole('checkbox',{name:'Delta'}).check();
 await panel(page).getByLabel('Comment (optional)').fill('Ship both');
 await page.reload();
 await expect(panel(page).getByRole('checkbox',{name:'Beta'})).toBeChecked();
 await expect(panel(page).getByRole('checkbox',{name:'Delta'})).toBeChecked();
 await expect(panel(page).getByRole('checkbox',{name:'Alpha'})).not.toBeChecked();
 await expect(panel(page).getByLabel('Comment (optional)')).toHaveValue('Ship both');
 const comment = panel(page).getByLabel('Comment (optional)');
 await comment.focus();
 data.approvals = [{id:'approval-new',status:'pending',title:'New approval'}];
 await expect(page.locator('[data-card="approval:approval-new"]')).toBeVisible({timeout:10000});
 await expect(comment).toBeFocused();
});

test('free-text question replies to a message that is not loaded in the chat', async ({page,serviceURL}) => {
 const data = {questions:[question(Q3,'release_name_q3 [task 77]',null,{body:'What should the release be called? Pick a short name.'})], messages:[]};
 await stub(page, data);
 let form = '';
 await page.route('**/api/messages/upload', route => {form = route.request().postData() || '';return route.fulfill({json:{}});});
 await page.goto(serviceURL+'/root');
 await expect(page.locator(`[data-message-id="${Q3}"]`)).toHaveCount(0);
 await panel(page).getByRole('button',{name:'Reply to What should the release be called?'}).click();
 await expect(panel(page)).not.toContainText('release_name_q3');
 await expect(page.locator('.compose-reply')).toContainText('What should the release be called?');
 const composer = page.getByLabel('Message Root');
 await expect(composer).toBeFocused();
 await composer.fill('Call it Aurora');
 await composer.press('Enter');
 await expect.poll(() => form).toContain(Q3);
 expect(form).toContain('name="reply_to"');
 expect(form).toContain('Call it Aurora');
});

test('narrow viewport shows a badge on the work toggle that opens the drawer', async ({page,serviceURL}) => {
 await page.setViewportSize({width:480,height:800});
 await page.addInitScript(() => localStorage.setItem('agent-chat.work-panel','hidden'));
 const data = {questions:[question(Q1,'Pick a database',single)], approvals:[{id:'approval-3',status:'pending',title:'Rotate keys'}]};
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 const toggle = page.locator('#work-toggle');
 await expect(toggle.locator('.decision-badge')).toContainText('2');
 await expect(toggle).toHaveAccessibleDescription('2 decisions waiting');
 await expect(page.locator('#work-panel')).toBeHidden();
 await toggle.click();
 await expect(page.locator('#work-panel')).toBeVisible();
 await expect(panel(page).getByRole('group',{name:/Pick a database/})).toBeVisible();
 await expect(page.locator('[data-card="approval:approval-3"]')).toBeVisible();
});

test('labels and titles are escaped', async ({page,serviceURL}) => {
 const evil = {mode:'single',options:[{id:'x"><img src=x onerror=window.__xss=1>',label:'<img src=x onerror=window.__xss=2>'},{id:'safe',label:'<b>bold</b>'}],min_selections:1,max_selections:1};
 const data = {questions:[question(Q1,'<script>window.__xss=3</script>Title',evil,{body:'<img src=x onerror=window.__xss=4>'})], approvals:[{id:'a-x',status:'pending',title:'<img src=x onerror=window.__xss=5>'}], messages:[rootMessage(Q1,'q',{choice:evil})]};
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 await expect(panel(page).getByRole('radio',{name:'<b>bold</b>'})).toBeVisible();
 await expect(panel(page).getByRole('radio',{name:'<img src=x onerror=window.__xss=2>'})).toBeVisible();
 await expect(panel(page)).toContainText('<img src=x onerror=window.__xss=4>');
 await expect(panel(page)).not.toContainText('<script>');
 await expect(panel(page).locator('img,script,b')).toHaveCount(0);
 await expect(page.locator(`[data-message-id="${Q1}"] .choice-summary img`)).toHaveCount(0);
 expect(await page.evaluate(() => window.__xss)).toBeUndefined();
});

test('an unavailable row shows its reason, keeps the draft and allows no submit', async ({page,serviceURL}) => {
 await page.addInitScript(id => {if(!sessionStorage.getItem('seeded')){sessionStorage.setItem('seeded','1');sessionStorage.setItem('agent-chat.choice-draft:'+id, JSON.stringify({selected:['sqlite'],note:'Keep it small'}));}}, Q1);
 const data = {questions:[question(Q1,'Pick a database',single,{answerable:false,unavailable_reason:'<b>Waiting</b> for the project owner'})]};
 await stub(page, data);
 let posts = 0;
 await page.route(`**/api/messages/${Q1}/choose`, route => {posts++;return route.fulfill({json:{}});});
 await page.goto(serviceURL+'/root');
 const group = panel(page).getByRole('group',{name:/Pick a database/});
 await expect(card(page,Q1).locator('.decision-unavailable')).toHaveText('<b>Waiting</b> for the project owner');
 await expect(page.locator('#decision-live')).toHaveText('Pick a database: <b>Waiting</b> for the project owner');
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeChecked();
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeDisabled();
 await expect(group.getByRole('radio',{name:'Postgres'})).toBeDisabled();
 await expect(group.getByLabel('Comment (optional)')).toHaveValue('Keep it small');
 await expect(group.getByLabel('Comment (optional)')).toBeDisabled();
 const submit = panel(page).getByRole('button',{name:'Submit answer'});
 await expect(submit).toBeDisabled();
 await expect(submit).toHaveAccessibleDescription('<b>Waiting</b> for the project owner');
 await page.evaluate(() => document.querySelector('form[data-choice-form]').requestSubmit());
 await expect(card(page,Q1)).not.toContainText(/Answered|no longer pending/);
 expect(posts).toBe(0);
 expect(JSON.parse(await page.evaluate(id => sessionStorage.getItem('agent-chat.choice-draft:'+id), Q1))).toEqual({selected:['sqlite'],note:'Keep it small'});
 await expect(card(page,Q1).locator('b')).toHaveCount(0);
});

test('a later refresh makes an unavailable row answerable again with the draft intact', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)], messages:[]};
 await stub(page, data);
 const bodies = [];
 await page.route(`**/api/messages/${Q1}/choose`, route => {bodies.push(route.request().postData());data.questions=[];return route.fulfill({json:{id:Q1,answer_id:'a',choice:{...single,selected_ids:['none']}}});});
 await page.goto(serviceURL+'/root');
 const group = panel(page).getByRole('group',{name:/Pick a database/});
 await group.getByRole('radio',{name:'Keep files'}).check();
 await group.getByLabel('Comment (optional)').fill('For now');
 data.questions = [question(Q1,'Pick a database',single,{answerable:false,unavailable_reason:'Ownership is changing.'})];
 data.messages = [rootMessage('m-1','Update one')];
 await expect(card(page,Q1).locator('.decision-unavailable')).toHaveText('Ownership is changing.',{timeout:10000});
 await expect(group.getByRole('radio',{name:'Keep files'})).toBeDisabled();
 await expect(group.getByRole('radio',{name:'Keep files'})).toBeChecked();
 await expect(page.locator('#decision-live')).toHaveText('Pick a database: Ownership is changing.');
 data.questions = [question(Q1,'Pick a database',single)];
 data.messages = [rootMessage('m-1','Update one'), rootMessage('m-2','Update two')];
 await expect(card(page,Q1).locator('.decision-unavailable')).toHaveCount(0,{timeout:10000});
 await expect(page.locator('#decision-live')).toHaveText('Pick a database can be answered again.');
 await expect(group.getByRole('radio',{name:'Keep files'})).toBeEnabled();
 await expect(group.getByRole('radio',{name:'Keep files'})).toBeChecked();
 await expect(group.getByLabel('Comment (optional)')).toHaveValue('For now');
 await panel(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('Answered: Keep files');
 expect(bodies).toEqual(['{"selected_ids":["none"],"note":"For now"}']);
});

test('near-identical questions are distinguishable and keep their own drafts', async ({page,serviceURL}) => {
 const body = 'Which database should Atlas use?\nThe current store is reaching its limits.';
 const first = {mode:'single',options:[{id:'pg',label:'Postgres'},{id:'sqlite',label:'SQLite'}],min_selections:1,max_selections:1};
 const second = {mode:'single',options:[{id:'pg',label:'Postgres'},{id:'mysql',label:'MySQL'}],min_selections:1,max_selections:1};
 const now = Date.now();
 const data = {
  questions:[question(Q1,'db_choice_v1',first,{body}), question(Q2,'db_choice_v1',second,{body})],
  messages:[rootMessage(Q1,body,{choice:first,at:new Date(now-3*3600e3).toISOString()}), rootMessage(Q2,body,{choice:second,at:new Date(now-5*60e3).toISOString()})],
 };
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 const one = panel(page).getByRole('group',{name:/Which database should Atlas use\?.*option “SQLite”/});
 const two = panel(page).getByRole('group',{name:/Which database should Atlas use\?.*option “MySQL”/});
 await expect(one).toBeVisible();
 await expect(two).toBeVisible();
 await expect(panel(page)).not.toContainText('db_choice_v1');
 await expect(card(page,Q1).locator('.decision-meta')).toHaveText('Atlas · asked 3 hours ago');
 await expect(card(page,Q2).locator('.decision-meta')).toHaveText('Atlas · asked 5 minutes ago');
 await one.getByRole('radio',{name:'Postgres'}).check();
 await two.getByRole('radio',{name:'MySQL'}).check();
 await two.getByLabel('Comment (optional)').fill('Second only');
 await page.reload();
 await expect(one.getByRole('radio',{name:'Postgres'})).toBeChecked();
 await expect(two.getByRole('radio',{name:'Postgres'})).not.toBeChecked();
 await expect(two.getByRole('radio',{name:'MySQL'})).toBeChecked();
 await expect(one.getByLabel('Comment (optional)')).toHaveValue('');
 await expect(two.getByLabel('Comment (optional)')).toHaveValue('Second only');
});

test('the waiting count shows on the collapsed toggle at desktop and narrow widths and updates after an answer', async ({page,serviceURL}) => {
 await page.addInitScript(() => localStorage.setItem('agent-chat.work-panel','hidden'));
 const data = {questions:[question(Q1,'Pick a database',single), question(Q2,'Pick release targets',multiple,{answerable:false,unavailable_reason:'Not yet.'})], approvals:[{id:'approval-4',status:'pending',title:'Rotate keys'}]};
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=data.questions.filter(q=>q.message_id!==Q1);return route.fulfill({json:{id:Q1,answer_id:'a',choice:{...single,selected_ids:['pg']}}});});
 await page.goto(serviceURL+'/root');
 const toggle = page.locator('#work-toggle');
 const badge = toggle.locator('.decision-badge');
 await expect(page.locator('#work-panel')).toBeHidden();
 await expect(badge).toHaveText('33 decisions waiting');
 await expect(badge).toBeVisible();
 await expect(toggle).toHaveAccessibleDescription('3 decisions waiting');
 await page.setViewportSize({width:480,height:800});
 await expect(badge).toBeVisible();
 await expect(toggle).toHaveAccessibleDescription('3 decisions waiting');
 await toggle.click();
 await expect(panel(page).getByRole('heading',{name:'Waiting for you (3)'})).toBeVisible();
 // The panel is the first block of the work panel.
 expect(await page.evaluate(() => document.querySelector('#work-panel-content').firstElementChild.classList.contains('decision-panel'))).toBe(true);
 await card(page,Q1).getByRole('radio',{name:'Postgres'}).check();
 await card(page,Q1).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('Answered: Postgres');
 await expect(toggle).toHaveAccessibleDescription('2 decisions waiting');
 await expect(panel(page).getByRole('heading',{name:'Waiting for you (2)'})).toBeVisible();
 await page.setViewportSize({width:1280,height:800});
 await toggle.click();
 await expect(page.locator('#work-panel')).toBeHidden();
 await expect(badge).toBeVisible();
 await expect(badge).toHaveText('22 decisions waiting');
});

test('a chat reply rejected by a structured question preserves the draft and points to Decisions', async ({page,serviceURL}) => {
 const data = {
  questions:[question(Q1,'Pick a database',single)],
  messages:[rootMessage(Q1,'Which database should Atlas use?',{choice:single})],
 };
 await stub(page, data);
 await page.route('**/api/messages/upload', route => route.fulfill({
  status:409,
  json:{error:'conflicting state: select an offered option on this product question'},
 }));
 await page.goto(serviceURL+'/root');
 await page.locator(`[data-message-id="${Q1}"]`).hover();
 await page.locator(`[data-reply="${Q1}"]`).click();
 await page.locator('#message').fill('Keep the migration small.');
 await page.locator('#message').press('Enter');
 await expect(page.getByText('Choose an option in Decisions. You can add your message there as a comment.')).toBeVisible();
 await expect(page.locator('#message')).toHaveValue('Keep the migration small.');
 expect(await page.evaluate(() => sessionStorage.getItem('pending-id:root'))).toBeNull();
});
