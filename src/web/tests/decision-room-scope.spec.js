import {test, expect} from './fixture.js';
import {randomUUID} from 'node:crypto';
import {spawnSync} from 'node:child_process';

const rootRoom = 'dm:operator:root';
const groupRoom = 'group:atlas';
const agentRoom = 'dm:operator:po-atlas';
const root = {id:'root',name:'Root',role:'root',project_id:'',status:'idle',model:'test'};
const po = {id:'po-atlas',name:'Atlas PO',role:'po',project_id:'atlas',status:'idle',model:'test'};
const atlas = {id:'atlas',name:'Atlas',status:'active',po_id:po.id};
const pixels = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jC1sAAAAASUVORK5CYII=','base64');
const single = {mode:'single',options:[{id:'a',label:'Layout A'},{id:'b',label:'Layout B'}],min_selections:1,max_selections:1};

const question = (id, room, title, extra={}) => ({
 message_id:id,room_id:room,project_id:'atlas',task_id:'',sender:'root',title,body:'',...extra,
});
function authorizedQuestions(image) {
 return [
 question('root-visual',rootRoom,'Settings layout',{choice:single,attachments:[image]}),
 question('root-legacy',rootRoom,'Route decision',{body:'Product question from Atlas PO (accepted report fixture).'}),
 question('group-legacy',groupRoom,'Group question'),
 question('dm-legacy',agentRoom,'DM question'),
  question('no-room',undefined,'Unknown origin'),
 ];
}

test('decisions, attachments, count and disclosure follow the conversation', async ({page, serviceURL}) => {
 const source = randomUUID();
 const upload = await page.request.post(serviceURL+'/api/messages/upload',{
  headers:{origin:serviceURL},
  multipart:{id:source,recipient:'root',text:'Isolated preview attachment fixture',
   files:{name:'Settings board.png',mimeType:'image/png',buffer:pixels}},
 });
 expect(upload.status()).toBe(201);
 const state = await page.request.get(serviceURL+'/api/state');
 const file = spawnSync('jq',['-er','--arg','id',source,'.messages[] | select(.id==$id) | .attachments[0].id'],
  {input:await state.text(),encoding:'utf8'});
 expect(file.status,file.stderr).toBe(0);
 const fileId = file.stdout.trim();
 const image = {id:fileId,name:'Settings board.png',media_type:'image/png',url:'/api/attachments/'+fileId};
 const initialQuestions = authorizedQuestions(image);
 let releaseRequest;
 let received;
 const started = new Promise(resolve=>{received=resolve;});
 const waiting = new Promise(resolve=>{releaseRequest=resolve;});
 let questions = initialQuestions;
 let messages = [];
 let queryCount=0;
 const approvals = [
  {id:'root-approval',status:'pending',title:'Root approval',room_id:rootRoom},
  {id:'group-approval',status:'pending',title:'Group approval',room_id:groupRoom},
  {id:'unlinked',status:'pending',title:'Room not proved',project_id:'atlas'},
 ];
 await page.route('**/api/state', route=>route.fulfill({json:{projects:[atlas],agents:[root,po],tasks:[],jobs:[],approvals,messages}}));
 await page.route('**/api/product-questions', async route=>{
  queryCount++;
  if(queryCount===1){received();await waiting;}
  await route.fulfill({json:questions});
 });

 const panel = page.locator('.decision-panel');
 const badge = page.locator('#work-toggle .decision-badge [aria-hidden=true]');
 const heading = panel.getByRole('button',{name:/Waiting for you/});

 await page.goto(serviceURL+'/root');
 await started;
 await page.locator('[data-project="atlas"]').click();
 await expect(panel.getByRole('article',{name:/Group approval/})).toBeVisible();
 await expect(panel.getByRole('article',{name:/Root approval/})).toHaveCount(0);
 await expect(badge).toHaveText('1');
 releaseRequest();
 await expect(badge).toHaveText('2');
 await expect(panel.getByRole('article',{name:/Group question/})).toBeVisible();
 await expect(panel.getByRole('article',{name:/Settings layout|Unknown origin|Room not proved/})).toHaveCount(0);
 await heading.focus();
 await page.keyboard.press('Enter');
 await expect(heading).toHaveAttribute('aria-expanded','false');
 await expect(heading).toBeFocused();
 await expect(panel.getByRole('article')).toHaveCount(0);

 await page.locator('[data-agent="po-atlas"]').click();
 await expect(badge).toHaveText('1');
 await expect(heading).toHaveAttribute('aria-expanded','true');
 await expect(panel.getByRole('article',{name:/DM question/})).toBeVisible();

 await page.getByRole('link',{name:'Debug',exact:true}).click();
 await expect(panel).toBeHidden();
 await expect(badge).toHaveCount(0);
 await page.getByRole('link',{name:/Root conversation/}).click();
 await expect(badge).toHaveText('3');
 await expect(panel.getByRole('article',{name:/Route decision/})).toBeVisible();
 await expect(panel.getByRole('article',{name:/Group question|DM question/})).toHaveCount(0);
 const visual = panel.getByRole('article',{name:/Settings layout/});
 await expect(page.locator('[data-message-id="root-visual"]')).toHaveCount(0);
 await expect(visual.locator('img')).toHaveJSProperty('naturalWidth',1);
 const download = visual.getByRole('link',{name:'Download Settings board.png'});
 await expect(download).toHaveAttribute('href',image.url+'?download=1');
 await visual.locator('.attachment-row').hover();
 await expect(download).toHaveCSS('pointer-events','auto');
 const [downloaded] = await Promise.all([page.waitForEvent('download'),download.click()]);
 expect(downloaded.suggestedFilename()).toBe('Settings board.png');
 await visual.getByRole('button',{name:'Preview Settings board.png'}).click();
 const preview = page.getByRole('dialog',{name:'Settings board.png'});
 await expect(preview.getByRole('img',{name:'Settings board.png'})).toHaveJSProperty('naturalWidth',1);
 await page.keyboard.press('Escape');
 await expect(preview).toBeHidden();

 questions = [...initialQuestions,question('group-new',groupRoom,'Another group question')];
 messages = [{id:'group-progress',room_id:groupRoom,sender:'service',recipient:groupRoom,role:'system',text:'Fixture refresh',at:'2026-01-01T00:00:01Z'}];
 await page.locator('[data-project="atlas"]').click();
 await expect(heading).toHaveAttribute('aria-expanded','false');
 await expect.poll(()=>queryCount,{timeout:15000}).toBeGreaterThan(1);
 await expect(badge).toHaveText('3');
 await expect(heading).toHaveAttribute('aria-expanded','false');
 await expect(panel.getByRole('article')).toHaveCount(0);
});
