import {test, expect} from './fixture.js';

const root = {id:'root',name:'Root',role:'root',project_id:'',status:'idle',model:'test'};
const atlas = {id:'atlas',name:'Atlas',status:'active',po_id:'po-atlas'};
const Q1 = '11111111-1111-4111-8111-111111111111';
const Q2 = '22222222-2222-4222-8222-222222222222';
const Q3 = '33333333-3333-4333-8333-333333333333';
const single = {mode:'single',options:[{id:'pg',label:'Postgres'},{id:'sqlite',label:'SQLite'},{id:'none',label:'Keep files'}],min_selections:1,max_selections:1};
const multiple = {mode:'multiple',options:[{id:'a',label:'Alpha'},{id:'b',label:'Beta'},{id:'c',label:'Gamma'},{id:'d',label:'Delta'}],min_selections:2,max_selections:3};
const rootMessage = (id, text, extra={}) => ({id,room_id:'dm:operator:root',sender:'root',recipient:'operator',role:'root',text,at:'2026-01-01T00:00:01Z',...extra});
const question = (id, title, choice, extra={}) => ({message_id:id,room_id:'dm:operator:root',project_id:'atlas',task_id:'',sender:'root',title,body:'',...(choice?{choice}:{}),...extra});

// Serves /api/state and /api/product-questions from mutable test data.
async function stub(page, data) {
 const counts = {state:0, questions:0};
 const defaults = (data.questions||[]).map(q=>rootMessage(q.message_id,q.body||q.title,q.choice?{choice:q.choice}:{}));
 for(const approval of data.approvals||[]){
  if(!(data.messages||[]).some(m=>m.approval_id===approval.id))defaults.push(rootMessage(approval.id,approval.title,{approval_id:approval.id}));
 }
 await page.route('**/api/state', route => {counts.state++;return route.fulfill({json:{projects:[atlas],agents:[root],tasks:[],jobs:[],approvals:(data.approvals||[]).map(approval=>({room_id:'dm:operator:root',...approval})),messages:[...defaults.filter(m=>!(data.messages||[]).some(actual=>actual.id===m.id)),...(data.messages||[])]}});});
 await page.route('**/api/product-questions', route => {counts.questions++;return route.fulfill({json:data.questions||[]});});
 return counts;
}
const panel = page => page.locator('section.decision-panel');
const chat = page => page.locator(".chat");
const card = (page, id) => page.locator(`[data-message-id="${id}"]`);
const decisionLink = (page, id) => panel(page).locator(`[data-decision-target="${id}"]`);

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
 const group = chat(page).getByRole('group',{name:/Pick a database/});
 await expect(group).toBeVisible();
 await expect(page.locator('#work-toggle .decision-badge')).toContainText('1');
 await expect(decisionLink(page,Q1)).toBeVisible();
 await expect(panel(page).locator('input,textarea,form')).toHaveCount(0);
 await group.getByRole('radio',{name:'Postgres'}).focus();
 await page.keyboard.press('ArrowDown');
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeChecked();
 await page.keyboard.press('Tab');
 await expect(group.getByLabel('Comment (optional)')).toBeFocused();
 await page.keyboard.press('Tab');
 await expect(chat(page).getByRole('button',{name:'Submit answer'})).toBeFocused();
 await page.keyboard.press('Enter');
 await expect(card(page,Q1)).toContainText('Selected: SQLite');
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
 const group = chat(page).getByRole('group',{name:/Pick release targets/});
 await expect(group).toContainText('Choose 2 to 3 options.');
 await group.getByRole('checkbox',{name:'Delta'}).check();
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q2).locator('.decision-error')).toHaveText('Choose 2 to 3 options.');
 expect(bodies).toEqual([]);
 await group.getByRole('checkbox',{name:'Alpha'}).check();
 await group.getByRole('checkbox',{name:'Gamma'}).check();
 await group.getByRole('checkbox',{name:'Beta'}).click();
 await expect(group.getByRole('checkbox',{name:'Beta'})).not.toBeChecked();
 await expect(page.locator('#decision-live')).toHaveText('You can choose at most 3 options.');
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q2)).toContainText('Selected: Alpha, Gamma, Delta');
 expect(bodies).toEqual(['{"selected_ids":["a","c","d"]}']);
});

test('approval quicklink focuses the original card and submits once', async ({page,serviceURL}) => {
 const id = 'approval-1';
 const data = {approvals:[{id,status:'pending',title:'Deploy to staging',body:'Ship build 42.',project_id:'atlas'}],
  messages:[rootMessage('m-approval','Approve the deploy?',{approval_id:id})]};
 await stub(page, data);
 let posts = 0, body = '', release;
 const wait = new Promise(resolve => {release = resolve;});
 await page.route(`**/api/approvals/${id}`, async route => {posts++;body=route.request().postData()||'';await wait;data.approvals=[{...data.approvals[0],status:'approved',decision_note:'Ship it'}];await route.fulfill({json:{id,status:'approved'}});});
 await page.goto(serviceURL+'/root');
 const original = card(page,'m-approval');
 await decisionLink(page,'m-approval').click();
 await expect(original).toBeFocused();
 await expect(panel(page).getByRole('button',{name:'Approve'})).toHaveCount(0);
 await original.getByLabel('Optional note').fill('Ship it');
 await original.getByRole('button',{name:'Approve'}).click();
 await expect(original.getByRole('button',{name:'Deny'})).toBeDisabled();
 expect(posts).toBe(1);
 expect(body).toBe('{"decision":"approved","note":"Ship it"}');
 release();
 await expect(original.getByRole('status')).toContainText('Approved');
 await expect(decisionLink(page,'m-approval')).toHaveCount(0);
 expect(posts).toBe(1);
});

test('rejected approval shows the server text after refreshing state', async ({page,serviceURL}) => {
 const id = 'approval-2';
 const data = {approvals:[{id,status:'pending',title:'Rotate keys'}],messages:[]};
 const counts = await stub(page, data);
 await page.route(`**/api/approvals/${id}`, route => route.fulfill({status:409,contentType:'text/plain',body:'conflict: approval decision note already recorded'}));
 await page.goto(serviceURL+'/root');
 const original = card(page,id);
 await expect(original).toBeVisible();
 const before = counts.state;
 await original.getByRole('button',{name:'Deny'}).click();
 await expect(original.getByRole('alert')).toHaveText('conflict: approval decision note already recorded');
 expect(counts.state).toBeGreaterThan(before);
 await expect(original.getByRole('button',{name:'Deny'})).toBeEnabled();
});
for (const [status, text] of [[400,'invalid: selection count must be 1'],[404,'absent: message is not a structured question']]) {
 test(`choose ${status} shows the plain server text and keeps the draft`, async ({page,serviceURL}) => {
  const data = {questions:[question(Q1,'Pick a database',single)]};
  await stub(page, data);
  let posts = 0;
  await page.route(`**/api/messages/${Q1}/choose`, route => {posts++;return route.fulfill({status,contentType:'text/plain',body:text});});
  await page.goto(serviceURL+'/root');
  await chat(page).getByRole('radio',{name:'Postgres'}).check();
  await chat(page).getByLabel('Comment (optional)').fill('Prefer managed');
  await chat(page).getByRole('button',{name:'Submit answer'}).click();
  await expect(card(page,Q1).locator('.decision-error')).toHaveText(text);
  await expect(page.locator('#decision-live')).toHaveText(text);
  await expect(chat(page).getByRole('radio',{name:'Postgres'})).toBeChecked();
  await expect(chat(page).getByLabel('Comment (optional)')).toHaveValue('Prefer managed');
  await expect(chat(page).getByRole('button',{name:'Submit answer'})).toBeEnabled();
  await expect(chat(page).getByRole('radio',{name:'SQLite'})).toBeEnabled();
  expect(posts).toBe(1);
 });
}

test('409 refetches and keeps a still-pending card with the server text', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 const counts = await stub(page, data);
 let fetchedAtConflict = 0;
 await page.route(`**/api/messages/${Q1}/choose`, route => {fetchedAtConflict = counts.questions;return route.fulfill({status:409,contentType:'text/plain',body:'conflict: a different selection is already settled'});});
 await page.goto(serviceURL+'/root');
 await chat(page).getByRole('radio',{name:'SQLite'}).check();
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1).locator('.decision-error')).toHaveText('conflict: a different selection is already settled');
 expect(counts.questions).toBeGreaterThan(fetchedAtConflict);
 await expect(chat(page).getByRole('radio',{name:'SQLite'})).toBeChecked();
});

test('409 then refetch without the card shows a neutral notice and clears the draft', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=[];return route.fulfill({status:409,contentType:'text/plain',body:'conflict: changed custody'});});
 await page.goto(serviceURL+'/root');
 await chat(page).getByRole('radio',{name:'SQLite'}).check();
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('This question is no longer pending.');
 await expect(card(page,Q1)).not.toContainText('Answered');
 await expect(card(page,Q1)).not.toContainText('changed custody');
 expect(await page.evaluate(id => sessionStorage.getItem('agent-chat.choice-draft:'+id), Q1)).toBeNull();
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
 await chat(page).getByRole('radio',{name:'Postgres'}).check();
 await chat(page).getByLabel('Comment (optional)').fill('Managed only');
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1).locator('.decision-error')).toHaveText('Could not confirm the answer. Retry sends the same answer.');
 // The frozen answer cannot be edited mid-retry.
 await expect(chat(page).getByRole('radio',{name:'SQLite'})).toBeDisabled();
 await expect(chat(page).getByLabel('Comment (optional)')).toBeDisabled();
 await page.reload();
 await expect(chat(page).getByRole('button',{name:'Retry same answer'})).toBeVisible();
 await chat(page).getByRole('button',{name:'Retry same answer'}).click();
 await expect(card(page,Q1)).toContainText('Selected: Postgres');
 expect(bodies).toEqual(['{"selected_ids":["pg"],"note":"Managed only"}','{"selected_ids":["pg"],"note":"Managed only"}']);
});

test('network error then refetch without the card shows a neutral notice', async ({page,serviceURL}) => {
 const data = {questions:[question(Q1,'Pick a database',single)]};
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=[];return route.abort('failed');});
 await page.goto(serviceURL+'/root');
 await chat(page).getByRole('radio',{name:'Postgres'}).check();
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('This question is no longer pending.');
 await expect(card(page,Q1)).not.toContainText('Answered');
});

test('a draft survives reload and focus stays on the card across re-renders', async ({page,serviceURL}) => {
 const data = {questions:[question(Q2,'Pick release targets',multiple)], approvals:[]};
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 await chat(page).getByRole('checkbox',{name:'Beta'}).check();
 await chat(page).getByRole('checkbox',{name:'Delta'}).check();
 await chat(page).getByLabel('Comment (optional)').fill('Ship both');
 await page.reload();
 await expect(chat(page).getByRole('checkbox',{name:'Beta'})).toBeChecked();
 await expect(chat(page).getByRole('checkbox',{name:'Delta'})).toBeChecked();
 await expect(chat(page).getByRole('checkbox',{name:'Alpha'})).not.toBeChecked();
 await expect(chat(page).getByLabel('Comment (optional)')).toHaveValue('Ship both');
 const comment = chat(page).getByLabel('Comment (optional)');
 await comment.focus();
 data.approvals = [{id:'approval-new',status:'pending',title:'New approval',room_id:'dm:operator:root',message_id:'m-new'}];
 data.messages = [rootMessage('m-new','New approval',{approval_id:'approval-new'})];
 await expect(decisionLink(page,'m-new')).toBeVisible({timeout:10000});
 await expect(comment).toBeFocused();
});

test('free-text quicklink reveals the exact chat message for Reply', async ({page,serviceURL}) => {
 const data = {questions:[question(Q3,'release_name_q3 [task 77]',null,{body:'What should the release be called? Pick a short name.'})], messages:[]};
 await stub(page, data);
 let form = '';
 await page.route('**/api/messages/upload', route => {form = route.request().postData() || '';return route.fulfill({json:{}});});
 await page.goto(serviceURL+'/root');
 await decisionLink(page,Q3).click();
 await expect(card(page,Q3)).toBeFocused();
 await card(page,Q3).hover();
 await card(page,Q3).locator('[data-reply]').click();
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
 await expect(chat(page).getByRole('group',{name:/Pick a database/})).toBeVisible();
 await expect(decisionLink(page,'approval-3')).toBeVisible();
});

test('labels and titles are escaped', async ({page,serviceURL}) => {
 const evil = {mode:'single',options:[{id:'x"><img src=x onerror=window.__xss=1>',label:'<img src=x onerror=window.__xss=2>'},{id:'safe',label:'<b>bold</b>'}],min_selections:1,max_selections:1};
 const data = {questions:[question(Q1,'<script>window.__xss=3</script>Title',evil,{body:'<img src=x onerror=window.__xss=4>'})], approvals:[{id:'a-x',status:'pending',title:'<img src=x onerror=window.__xss=5>'}], messages:[rootMessage(Q1,'q',{choice:evil})]};
 await stub(page, data);
 await page.goto(serviceURL+'/root');
 await expect(chat(page).getByRole('radio',{name:'<b>bold</b>'})).toBeVisible();
 await expect(chat(page).getByRole('radio',{name:'<img src=x onerror=window.__xss=2>'})).toBeVisible();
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
 const group = chat(page).getByRole('group',{name:/Pick a database/});
 await expect(card(page,Q1).locator('.decision-unavailable')).toHaveText('<b>Waiting</b> for the project owner');
 await expect(page.locator('#decision-live')).toHaveText('Pick a database: <b>Waiting</b> for the project owner');
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeChecked();
 await expect(group.getByRole('radio',{name:'SQLite'})).toBeDisabled();
 await expect(group.getByRole('radio',{name:'Postgres'})).toBeDisabled();
 await expect(group.getByLabel('Comment (optional)')).toHaveValue('Keep it small');
 await expect(group.getByLabel('Comment (optional)')).toBeDisabled();
 const submit = chat(page).getByRole('button',{name:'Submit answer'});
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
 const group = chat(page).getByRole('group',{name:/Pick a database/});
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
 await chat(page).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('Selected: Keep files');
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
 const one = card(page,Q1);
 const two = card(page,Q2);
 await expect(decisionLink(page,Q1)).toContainText('option “SQLite”');
 await expect(decisionLink(page,Q2)).toContainText('option “MySQL”');
 await expect(one).toBeVisible();
 await expect(two).toBeVisible();
 await expect(panel(page)).not.toContainText('db_choice_v1');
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
 const data = {
  questions:[
   question(Q1,'Pick a database',single),
   question(Q2,'Pick release targets',multiple,{answerable:false,unavailable_reason:'Not yet.'}),
   question(Q3,'Pick another room’s targets',multiple,{room_id:'group:atlas'}),
  ],
  approvals:[{id:'approval-4',status:'pending',title:'Rotate keys'}],
  messages:[rootMessage(Q3,'Pick another room’s targets',{room_id:'group:atlas',sender:'service',recipient:'group:atlas',choice:multiple})],
 };
 await stub(page, data);
 await page.route(`**/api/messages/${Q1}/choose`, route => {data.questions=data.questions.filter(q=>q.message_id!==Q1);return route.fulfill({json:{id:Q1,answer_id:'a',choice:{...single,selected_ids:['pg']}}});});
 await page.goto(serviceURL+'/root');
 const toggle = page.locator('#work-toggle');
 const badge = toggle.locator('.decision-badge');
 await expect(page.locator('#work-panel')).toBeHidden();
 await expect(badge).toHaveText('22 decisions waiting');
 await expect(badge).toBeVisible();
 await expect(toggle).toHaveAccessibleDescription('2 decisions waiting');
 await page.setViewportSize({width:480,height:800});
 await expect(badge).toBeVisible();
 await expect(toggle).toHaveAccessibleDescription('2 decisions waiting');
 await toggle.click();
 await expect(panel(page).getByRole('heading',{name:'Waiting for you (2)'})).toBeVisible();
 await expect(decisionLink(page,Q2)).toHaveCount(0);
 await expect(decisionLink(page,Q3)).toHaveCount(0);
 await expect(card(page,Q2).locator('.decision-unavailable')).toHaveText('Not yet.');
 await expect(card(page,Q2).getByRole('button',{name:'Submit answer'})).toBeDisabled();
 // The panel is the first block of the work panel.
 expect(await page.evaluate(() => document.querySelector('#work-panel-content').firstElementChild.classList.contains('decision-panel'))).toBe(true);
 await card(page,Q1).getByRole('radio',{name:'Postgres'}).check();
 await card(page,Q1).getByRole('button',{name:'Submit answer'}).click();
 await expect(card(page,Q1)).toContainText('Selected: Postgres');
 await expect(toggle).toHaveAccessibleDescription('1 decision waiting');
 await expect(panel(page).getByRole('heading',{name:'Waiting for you (1)'})).toBeVisible();
 await page.setViewportSize({width:1280,height:800});
 await toggle.click();
 await expect(page.locator('#work-panel')).toBeHidden();
 await expect(badge).toBeVisible();
 await expect(badge).toHaveText('11 decision waiting');
});

test('a chat reply rejected by a structured question preserves the draft and points to the question in chat', async ({page,serviceURL}) => {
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
 await expect(page.getByText('Choose an option on the question in chat. You can add your message there as a comment.')).toBeVisible();
 await expect(page.locator('#message')).toHaveValue('Keep the migration small.');
 expect(await page.evaluate(() => sessionStorage.getItem('pending-id:root'))).toBeNull();
 await page.getByRole('button',{name:'Cancel reply',exact:true}).click();
 await expect(page.locator('.compose-reply')).toHaveCount(0);
 await expect(page.locator('#message')).toHaveValue('Keep the migration small.');
 await page.reload();
 await expect(page.locator('.compose-reply')).toHaveCount(0);
 await expect(page.locator('#message')).toHaveValue('Keep the migration small.');
});

const PENDING_REPLY = '44444444-4444-4444-8444-444444444444';
const ANSWERED_REPLY = '55555555-5555-4555-8555-555555555555';
const savedComment = 'Keep the migration small.';

for(const scenario of [
 {name:'× with an erased draft',draft:'',key:'click'},
 {name:'Escape with an unrelated draft',draft:'An unrelated note for Root.',key:'Escape'},
]) {
 test(`a legacy structured reply can be removed with ${scenario.name} after an inline answer`,async ({page,serviceURL})=>{
  const data = {
   questions:[question(Q1,'Pick a database',single),question(Q2,'Reply to another question',null)],
   messages:[rootMessage(Q1,'Which database should Atlas use?',{choice:single})],
  };
  await stub(page,data);
  let uploads=0;
  await page.route('**/api/messages/upload',route=>{uploads++;return route.fulfill({status:500});});
  await page.route(`**/api/messages/${Q1}/choose`,async route=>{
   await page.evaluate(({pending,quote,saved,draft})=>{
    sessionStorage.setItem('pending-id:root',pending);
    sessionStorage.setItem('pending-reply:root',quote);
    sessionStorage.setItem('pending-text:root',saved);
    sessionStorage.setItem('draft-reply:root',quote);
    sessionStorage.setItem('draft-text:root',draft);
   },{pending:PENDING_REPLY,quote:Q1,saved:savedComment,draft:scenario.draft});
   const choice={...single,selected_ids:['sqlite']};
   data.questions=data.questions.filter(item=>item.message_id!==Q1);
   data.messages=[
    rootMessage(Q1,'Which database should Atlas use?',{choice}),
    {id:ANSWERED_REPLY,room_id:'dm:operator:root',sender:'operator',recipient:'root',role:'operator',
     text:`Operator selected options for product question ${Q1}:\n- SQLite (sqlite)\n\nOperator note: ${savedComment}`,
     at:'2026-01-01T00:00:02Z',reply_to:Q1},
   ];
   return route.fulfill({json:{id:Q1,answer_id:ANSWERED_REPLY,choice}});
  });
  await page.goto(serviceURL+'/root');
  await card(page,Q1).getByRole('radio',{name:'SQLite'}).check();
  await card(page,Q1).getByLabel('Comment (optional)').fill(savedComment);
  await card(page,Q1).getByRole('button',{name:'Submit answer'}).click();
  await expect(page.locator(`[data-message-id="${ANSWERED_REPLY}"]`)).toBeVisible();
  await expect(page.locator('#message')).toHaveValue(scenario.draft);
  expect(await page.evaluate(()=>sessionStorage.getItem('pending-id:root'))).toBeNull();
  if(scenario.key==='click')await page.getByRole('button',{name:'Cancel reply',exact:true}).click();
  else await page.locator('#message').press('Escape');
  await expect(page.locator('.compose-reply')).toHaveCount(0);
  await page.reload();
  await expect(page.locator('#message')).toHaveValue(scenario.draft);
  await expect(page.locator('.compose-reply')).toHaveCount(0);
  await decisionLink(page,Q2).click();
  await card(page,Q2).hover();
  await card(page,Q2).locator('[data-reply]').click();
  await expect(page.locator('.compose-reply')).toContainText('Reply to another question');
  expect(uploads).toBe(0);
 });
}

for(const withFile of [false,true]) {
 test(`dismissing an unconfirmed reply keeps new Enter separate and makes saved retry explicit (files=${withFile})`,async ({page,serviceURL})=>{
  const data = {
   messages:[rootMessage(Q1,'Ordinary Root message'),rootMessage(Q2,'A different Root question')],
   questions:[question(Q2,'A different Root question',null)],
  };
  await stub(page,data);
  await page.addInitScript(({pending,quote,withFile})=>{
   if(sessionStorage.getItem('legacy-probe-seeded'))return;
   sessionStorage.setItem('legacy-probe-seeded','1');
   sessionStorage.setItem('pending-id:root',pending);
   sessionStorage.setItem('pending-reply:root',quote);
   sessionStorage.setItem('pending-text:root','Unconfirmed earlier message.');
   sessionStorage.setItem('pending-files:root',withFile?'yes':'no');
   sessionStorage.setItem('draft-reply:root',quote);
   sessionStorage.setItem('draft-text:root','New unsent text.');
  },{pending:PENDING_REPLY,quote:Q1,withFile});
  const uploads=[];
  await page.route('**/api/messages/upload',route=>{
   const body=route.request().postData()||'';
   const field=name=>body.match(new RegExp(`name="${name}"\\r\\n\\r\\n([^\\r\\n]*)`))?.[1];
   uploads.push({id:field('id'),reply:field('reply_to'),text:field('text'),oldFile:body.includes('filename="original.txt"')});
   return route.fulfill({status:201,json:{id:field('id')}});
  });
  await page.goto(serviceURL+'/root');
  if(withFile)await page.locator('#file-input').setInputFiles({name:'original.txt',mimeType:'text/plain',buffer:Buffer.from('original bytes')});
  await page.locator('#message').press('Enter');
  await expect(page.getByText('Cancel the earlier reply to save it separately and send this draft.')).toBeVisible();
  expect(uploads).toEqual([]);
  await page.getByRole('button',{name:'Cancel reply',exact:true}).click();
  await expect(page.locator('.compose-reply')).toHaveCount(0);
  await expect(page.locator('#message')).toHaveValue('New unsent text.');
  if(!withFile)await page.reload();
  await expect(page.locator('#message')).toHaveValue('New unsent text.');
  expect(await page.evaluate(()=>sessionStorage.getItem('pending-id:root'))).toBeNull();
  const saved=page.locator('details').filter({has:page.getByText('Earlier saved message',{exact:true})});
  await saved.locator('summary').click();
  await saved.getByRole('button',{name:'Check delivery'}).click();
  expect(uploads).toEqual([]);
  await decisionLink(page,Q2).click();
  await card(page,Q2).hover();
  await card(page,Q2).locator('[data-reply]').click();
  await expect(page.locator('.compose-reply')).toContainText('A different Root question');
  await page.locator('#message').press('Enter');
  await expect.poll(()=>uploads.length).toBe(1);
  expect(uploads[0]).toMatchObject({reply:Q2,text:'New unsent text.',oldFile:false});
  expect(uploads[0].id).toBeTruthy();
  expect(uploads[0].id).not.toBe(PENDING_REPLY);
  await expect(page.locator('#message')).toHaveValue('');
  await page.locator('#message').fill('Still an unrelated draft.');
  if(!await saved.getByRole('button',{name:'Retry saved message'}).isVisible())await saved.locator('summary').click();
  await saved.getByRole('button',{name:'Retry saved message'}).click();
  await expect.poll(()=>uploads.length).toBe(2);
  expect(uploads[1]).toEqual({id:PENDING_REPLY,reply:Q1,text:'Unconfirmed earlier message.',oldFile:withFile});
  await expect(page.locator('#message')).toHaveValue('Still an unrelated draft.');
 });
}
