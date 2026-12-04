import { test, expect } from './fixture.js';

test('Root uses the ordinary message and attachment composer', async ({page, serviceURL})=>{
 await page.goto(serviceURL);
 const composer=page.getByRole('textbox',{name:'Message Root'});
 await expect(composer).toBeVisible();
 await expect(page.getByText('Local candidate',{exact:true})).toHaveCount(0);
 await expect(page.getByText('Import tracker issues',{exact:false})).toHaveCount(0);
 await page.getByRole('button',{name:'Add attachment'}).click();
 const menu=page.locator('#attachment-menu');
 await expect(menu.getByRole('button')).toHaveCount(1);

 const choosing=page.waitForEvent('filechooser');
 await menu.getByRole('button',{name:'Upload a file'}).click();
 await (await choosing).setFiles({
  name:'root-reference.txt',mimeType:'text/plain',buffer:Buffer.from('Example reference'),
 });
 await composer.fill('Please keep this example in Root chat.');
 await composer.press('Enter');
 await expect(page.getByText('Please keep this example in Root chat.',{exact:true})).toBeVisible();
 await expect(page.getByRole('link',{name:'Download root-reference.txt'})).toBeVisible();
});

test('Root keeps real approvals on their original cards across reload', async ({page, service})=>{
 const {DatabaseSync}=await import('node:sqlite');
 const fixtures=[
  {id:'11111111-1111-4111-8111-111111111111',message:'old-card',title:'Review existing settings boards',decision:'approved',note:'Keep these boards in review.'},
  {id:'22222222-2222-4222-8222-222222222222',message:'approve-card',title:'Review a new comparison',decision:'approved',note:'Keep the original comparison.'},
  {id:'33333333-3333-4333-8333-333333333333',message:'deny-card',title:'Review an alternate comparison',decision:'denied',note:'Keep the alternate in review.'},
 ];
 const db=new DatabaseSync(service.db);
 try {
  db.exec('BEGIN');
  const approval=db.prepare("INSERT INTO approvals(id,requested_by,title,body,status) VALUES(?,'root',?,'Original request details','pending')");
  const message=db.prepare("INSERT INTO messages(id,sender,recipient,role,text,at,room_id) VALUES(?,'root','operator','root',?,?,'dm:operator:root')");
  const delivery=db.prepare('INSERT INTO approval_deliveries(approval_id,message_id) VALUES(?,?)');
  for(const item of fixtures){
   approval.run(item.id,item.title);
   message.run(item.message,item.title+'\n\nOriginal request details',Date.now());
   delivery.run(item.id,item.message);
  }
  db.exec('COMMIT');
 } finally {db.close();}

 const [historical,...pending]=fixtures;
 const approvalURL=id=>service.url+'/api/approvals/'+id;
 const old=await page.request.post(approvalURL(historical.id),{data:{decision:historical.decision,note:historical.note}});
 expect(old.ok()).toBe(true);
 await page.goto(service.url);

 const card=item=>page.locator('[data-message-id="'+item.message+'"]');
 for(const item of pending){
  const original=card(item);
  await original.getByLabel('Optional note').fill(item.note);
  const response=page.waitForResponse(r=>r.url()===approvalURL(item.id) && r.request().method()==='POST');
  await original.getByRole('button',{name:item.decision==='approved'?'Approve':'Deny',exact:true}).click();
  expect((await response).ok()).toBe(true);
  await expect(original.getByRole('status')).toContainText(item.note);
 }
 const authored='Operator approved “Review existing settings boards”. This is my own message.';
 await page.getByRole('textbox',{name:'Message Root'}).fill(authored);
 await page.getByRole('textbox',{name:'Message Root'}).press('Enter');
 await expect(page.getByText(authored,{exact:true})).toBeVisible();

 for(const beforeReload of [true,false]){
  if(!beforeReload)await page.reload();
  await expect(page.getByText(authored,{exact:true})).toBeVisible();
  for(const item of fixtures){
   await expect(card(item)).toContainText('Original request details');
   await expect(card(item).getByRole('status')).toContainText(item.decision==='approved'?'Approved':'Denied');
   await expect(page.getByText(item.note,{exact:true})).toHaveCount(1);
  }
  await expect(page.getByText('Operator decision note:',{exact:false})).toHaveCount(0);
 }
});
