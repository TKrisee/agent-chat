import {test, expect} from 'playwright/test';
import {fileURLToPath} from 'node:url';

const origin = 'http://decision-feedback.test';
const room = 'dm:operator:root';
const cardID = 'feedback-card';
const choice = {mode:'single', min_selections:1, max_selections:1, options:[{id:'a',label:'Layout A'},{id:'b',label:'Layout B'}]};
const card = {message_id:cardID, room_id:room, sender:'root', title:'Settings layout', body:'Choose a layout.', choice};
const message = {id:cardID, room_id:room, sender:'root', recipient:'operator', role:'root',
 text:'Settings layout\n\nChoose a layout.', choice, at:'2026-01-01T00:00:01Z'};

test('unavailable choices leave the actionable count and keep the draft in chat', async ({page}) => {
 let unavailable = false;
 const reason = 'The project owner’s model provider is temporarily unavailable.';
 await page.route(origin+'/**', route=>{
  const {pathname} = new URL(route.request().url());
  if(pathname==='/api/codex-setup')return route.fulfill({headers:{'X-AgentChat-Codex-State':'not_required'},body:''});
  if(pathname==='/api/product-questions')return route.fulfill({json:[{...card,answerable:!unavailable,unavailable_reason:reason}]});
  if(pathname==='/api/state')return route.fulfill({json:{projects:[],agents:[{id:'root',name:'Root',role:'root',status:'idle'}],
   tasks:[],jobs:[],approvals:[],messages:[message]}});
  if(pathname.startsWith('/api/'))return route.fulfill({status:404});
  const file = pathname.startsWith('/assets/') ? 'assets/'+pathname.split('/').at(-1) : 'index.html';
  return route.fulfill({path:fileURLToPath(new URL('../dist/'+file,import.meta.url))});
 });

 const heading = page.locator('.decision-panel').getByRole('button',{name:/Waiting for you/});
 const badge = page.locator('#work-toggle .decision-badge [aria-hidden=true]');
 const panelLink = page.locator('.decision-panel a[data-decision-target="'+cardID+'"]');
 const cardMessage = page.locator('[data-message-id="'+cardID+'"]');
 const radio = cardMessage.getByRole('radio',{name:'Layout B'});
 const note = cardMessage.getByRole('textbox',{name:'Comment (optional)'});
 const submit = cardMessage.getByRole('button',{name:'Submit answer'});

 await page.goto(origin+'/root');
 await expect(heading).toHaveText('Waiting for you (1)');
 await expect(badge).toHaveText('1');
 await radio.check();
 await note.fill('Keep this draft.');

 unavailable = true;
 await page.reload();
 await expect(heading).toHaveText('Waiting for you (0)');
 await expect(badge).toHaveCount(0);
 await expect(panelLink).toHaveCount(0);
 await expect(cardMessage).toContainText(reason);
 await expect(submit).toBeDisabled();
 await expect(radio).toBeChecked();
 await expect(note).toBeDisabled();
 await expect(note).toHaveValue('Keep this draft.');

 unavailable = false;
 await page.reload();
 await expect(heading).toHaveText('Waiting for you (1)');
 await expect(panelLink).toBeVisible();
 await expect(badge).toHaveText('1');
 await expect(submit).toBeEnabled();
 await expect(radio).toBeChecked();
 await expect(note).toHaveValue('Keep this draft.');
});
