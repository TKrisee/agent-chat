import {test, expect} from './fixture.js';

const rootRoom = 'dm:operator:root';
const root = {id:'root', name:'Root', role:'root', status:'idle', model:'test'};
const exact = '11111111-1111-4111-8111-111111111111';
const wrong = '22222222-2222-4222-8222-222222222222';
const attachment = {id:'33333333-3333-4333-8333-333333333333', name:'original-evidence.txt', media_type:'text/plain', size:14};
const choice = {
 mode:'single', min_selections:1, max_selections:1,
 options:[{id:'one', label:'First option'}, {id:'two', label:'Second option'}],
};
const card = {message_id:exact, room_id:rootRoom, sender:'root', title:'Old exact question', body:'Choose a verified option.', choice};

function rootMessage(id, text, extras={}) {
 return {id, room_id:rootRoom, sender:'root', recipient:'operator', role:'root', text, at:'2026-01-01T00:00:00Z', ...extras};
}

async function mockHistory(page, questions, messages) {
 const readPosts = [];
 await page.route('**/api/state', route=>route.fulfill({json:{messages,projects:[],tasks:[],agents:[root],jobs:[],approvals:[]}}));
 await page.route('**/api/product-questions', route=>route.fulfill({json:questions}));
 await page.route('**/api/messages/read', route=>{
  readPosts.push(route.request().postData()||'');
  return route.fulfill({status:204});
 });
 return readPosts;
}

test('the quicklink jumps to an old original in full history without marking it read or losing the draft', async ({page,serviceURL})=>{
 const messages=[rootMessage(exact,card.body,{choice,attachments:[attachment]}),
  ...Array.from({length:115},(_,i)=>rootMessage(`new-${i}`,`Later Root message ${i}`,{operator_read_at:'2026-01-01T00:00:10Z'})),
 ];
 const reads=await mockHistory(page,[card],messages);
 await page.goto(serviceURL+'/root');
 const original=page.locator(`#chat-scroll [data-message-id="${exact}"]`);
 const quicklink=page.locator(`a[data-decision-target="${exact}"]`);
 await expect(quicklink).toHaveAccessibleName(/Choose a verified option/);
 await page.locator('#message').fill('Keep this unrelated draft.');
 await page.locator('#chat-scroll').evaluate(viewport=>{viewport.scrollTop=viewport.scrollHeight;});
 await expect(original).not.toBeInViewport();
 await quicklink.click();
 await expect(original).toBeFocused();
 await expect(original).toHaveClass(/decision-jump-target/);
 await expect(original.getByRole('radio',{name:'First option'})).toBeVisible();
 await expect(original.getByText('original-evidence.txt',{exact:true})).toBeVisible();
 await expect(page.locator('#message')).toHaveValue('Keep this unrelated draft.');
 await expect(page.locator('#chat-scroll [data-message-id]')).toHaveCount(116);
 await expect(page.locator('#chat-scroll').getByText('Later Root message 114',{exact:true})).toBeAttached();
 expect(reads.every(body=>!body.includes(exact))).toBe(true);
});

test('a stale quicklink refuses an exact ID from a different room',async ({page,serviceURL})=>{
 const message={...rootMessage(wrong,'Private conversation sentinel.'),room_id:'dm:operator:other',sender:'other',role:'po'};
 await mockHistory(page,[{...card,message_id:wrong,title:'Unavailable exact question',body:'Should we retain the proposed review sequence?'}],[message]);
 await page.goto(serviceURL+'/root');
 const quicklink=page.locator(`a[data-decision-target="${wrong}"]`);
 await expect(quicklink).toHaveAccessibleName(/Should we retain the proposed review sequence/);
 await quicklink.click();
 await expect(page.getByText('The original message is unavailable.',{exact:true})).toBeVisible();
 await expect(page.locator('.decision-jump-target')).toHaveCount(0);
 await expect(page.getByText('Private conversation sentinel.',{exact:true})).toHaveCount(0);
 await expect(page).toHaveURL(/\/root$/);
});
