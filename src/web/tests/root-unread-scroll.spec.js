import { spawnSync } from 'node:child_process';
import { test, expect } from './fixture.js';

test('Root room tracks only seen messages and resumes after a navigation jump', async ({page, serviceURL}) => {
  const reads = new Set();
  const messages = Array.from({length:10}, (_, i) => ({
    id: 'm'+i, room_id:'dm:operator:root', sender:'root', recipient:'operator', role:'root',
    text: i === 3 ? 'Tall Root answer.\n\n'.repeat(100) : 'Root answer '+i,
    at:new Date(Date.UTC(2026,0,1,0,0,i)).toISOString(),
    ...(i === 0 ? {operator_read_at:'2026-01-01T01:00:00Z'} : {}),
    ...(i === 9 ? {approval_id:'decision'} : {}),
  }));
  const state = {
    projects:[], agents:[{id:'root',name:'Root',role:'root',status:'idle'}], tasks:[], jobs:[], approvals:[{id:'decision',status:'pending'}], messages,
  };
  await page.route('**/api/state', route => route.fulfill({status:200,json:state}));
  await page.route('**/api/messages/read', route => {
    const found = spawnSync('jq',['-r','.message_ids[]'],{input:route.request().postData(),encoding:'utf8'});
    expect(found.status).toBe(0);
    for (const id of found.stdout.trim().split('\n')) {
      reads.add(id);
      state.messages.find(m => m.id === id).operator_read_at = '2026-01-01T01:00:01Z';
    }
    if (reads.has('m3') && !state.messages.some(m => m.id === 'new-arrival')) {
      state.messages.push({
        id:'new-arrival',room_id:'dm:operator:root',sender:'root',recipient:'operator',role:'root',
        text:'Arrived while you were reading earlier messages.',at:'2026-01-01T01:30:00Z',
      });
    }
    return route.fulfill({status:204});
  });

  // Prevent auto-observation until initial navigation and the jump settle.
  await page.addInitScript(() => {
    Object.defineProperty(document,'hidden',{configurable:true,get:()=>!window.fixtureForeground});
  });
  await page.goto(serviceURL);
  await page.addStyleTag({content:'.message { min-height: 230px !important; }'});
  await expect(page.getByRole('button',{name:'Jump to latest read message'})).toBeVisible();
  await expect(page.locator('[data-message-id=m1]')).toBeInViewport();
  await expect(page.locator('[data-message-id=m9]')).not.toBeInViewport();
  // Wait beyond the scroll receipt debounce so a hidden-tab read would be observable.
  await page.waitForTimeout(300);
  expect([...reads]).toEqual([]);
  await page.getByRole('button',{name:'Jump to latest read message'}).click();
  await page.evaluate(() => {
    window.fixtureForeground = true;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  const scroll = page.locator('#chat-scroll');
  const moveTo = id => scroll.evaluate((element,id) => {
    const target = element.querySelector('[data-message-id='+id+']');
    element.scrollTop += target.getBoundingClientRect().top - element.getBoundingClientRect().top + 80;
  },id);
  // A scrollbar-style move fires scroll without a wheel, touch or key event.
  await moveTo('m3');
  await expect(page.locator('[data-message-id=m3]')).toBeInViewport();
  await expect.poll(() => reads.has('m3')).toBe(true);
  expect(reads.has('m2')).toBe(false);
  expect(reads.has('m9')).toBe(false);
  await expect(page.locator('[data-message-id=new-arrival]')).toBeAttached();
  await expect(page.locator('[data-message-id=new-arrival]')).not.toBeInViewport();
  expect(reads.has('new-arrival')).toBe(false);
  const card = page.locator('[data-message-id=m9]');
  await expect(card.getByRole('button',{name:'Approve',exact:true})).toBeAttached();
  await moveTo('m9');
  await expect.poll(() => reads.has('m9')).toBe(true);
  await expect(card.getByRole('button',{name:'Approve',exact:true})).toBeEnabled();

  await page.getByRole('button',{name:'Mark as read',exact:true}).click();
  await expect.poll(() => reads.size).toBe(10);
  await expect(page.getByRole('button',{name:'Mark as read',exact:true})).toHaveCount(0);
});
