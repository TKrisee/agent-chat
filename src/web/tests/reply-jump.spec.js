import { test, expect } from './fixture.js';

test('reply quote jumps to its exact original in the current room', async ({page, serviceURL}) => {
 const messages=Array.from({length:24},(_,i)=>({id:`m${i}`,room_id:'group:atlas',project_id:'atlas',sender:'po',recipient:'group:atlas',role:'po',text:`Message ${i}`,at:'2026-01-01T00:00:00Z',operator_read_at:'2026-01-01T00:00:01Z',...(i===23?{reply_to:'m3'}:{})}));
 const state={projects:[{id:'atlas',name:'Atlas',po_id:'po'}],agents:[{id:'root',name:'Root',role:'root',status:'idle'},{id:'po',name:'PO',role:'po',project_id:'atlas',status:'idle'}],tasks:[],jobs:[],messages};
 await page.route('**/api/state',route=>route.fulfill({status:200,json:state}));
 let reads=0;
 await page.route('**/api/messages/read',route=>{reads++;return route.fulfill({status:204});});
 await page.goto(serviceURL);
 await page.addStyleTag({content:'.message { min-height: 160px !important; }'});
 await page.locator('[data-project="atlas"]').click();
 const quote=page.locator('[data-message-id="m23"]').getByRole('button',{name:'Go to replied message'});
 await expect(quote).toBeVisible();
 await quote.focus();
 await page.keyboard.press('Enter');
 const original=page.locator('[data-message-id="m3"]');
 await expect(original).toBeInViewport();
 await expect.poll(()=>original.evaluate(el=>Math.abs(el.getBoundingClientRect().top-el.closest('#chat-scroll').getBoundingClientRect().top))).toBeLessThan(3);
 expect(reads).toBe(0);
});

test('Escape dismisses reply after the mention picker and sends the preserved draft normally', async ({page, serviceURL}) => {
 const po='11111111-1111-4111-8111-111111111111';
 const state={projects:[{id:'atlas',name:'Atlas',po_id:po}],agents:[{id:'root',name:'Root',role:'root',status:'idle'},{id:po,name:'PO',role:'po',project_id:'atlas',status:'idle'}],tasks:[],jobs:[],messages:[{id:'m1',room_id:'group:atlas',project_id:'atlas',sender:po,recipient:'group:atlas',role:'po',text:'Original message',at:'2026-01-01T00:00:00Z'}]};
 await page.route('**/api/state',route=>route.fulfill({status:200,json:state}));
 let submitted;
 await page.route('**/api/messages/upload',async route=>{
  const request=route.request();
  const form=await new Response(request.postDataBuffer(),{headers:{'content-type':request.headers()['content-type']}}).formData();
  submitted={text:form.get('text'),reply:form.get('reply_to'),files:form.getAll('files').map(f=>f.name)};
  await route.fulfill({status:200,body:'{}'});
 });
 await page.goto(serviceURL);
 await page.locator('[data-project="atlas"]').click();
 await page.locator('[data-message-id="m1"]').hover();
 await page.locator('[data-message-id="m1"] [data-reply]').click();
 const composer=page.locator('#message');
 await composer.fill('Draft message');
 await page.locator('#file-input').setInputFiles({name:'evidence.txt',mimeType:'text/plain',buffer:Buffer.from('evidence')});
 await composer.focus();
 await composer.press('End');
 await composer.type(' @');
 await expect(page.getByRole('listbox')).toBeVisible();
 await composer.press('Escape');
 await expect(page.locator('#cancel-reply')).toBeVisible();
 await composer.press('Escape');
 await expect(page.locator('#cancel-reply')).toHaveCount(0);
 await expect(composer).toHaveValue('Draft message @');
 await expect(composer).toBeFocused();
 await expect(page.getByText('evidence.txt')).toBeVisible();
 await composer.press('Enter');
 await expect.poll(()=>submitted).toBeTruthy();
 expect(submitted.text).toBe('Draft message @');
 expect(submitted.reply).toBeNull();
 expect(submitted.files).toEqual(['evidence.txt']);
});
