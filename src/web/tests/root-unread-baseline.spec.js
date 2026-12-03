import { spawnSync } from 'node:child_process';
import { test, expect } from './fixture.js';

test('a scrollbar move after a Root quote jump marks the newly seen answer', async ({page, serviceURL}) => {
  const reads = new Set();
  const messages = Array.from({length:10}, (_, i) => ({
    id: 'm'+i, room_id:'dm:operator:root', sender:'root', recipient:'operator', role:'root',
    text: i === 3 ? 'Tall Root answer.\n\n'.repeat(100) : 'Root answer '+i,
    at:new Date(Date.UTC(2026,0,1,0,0,i)).toISOString(),
    ...(i !== 3 ? {operator_read_at:'2026-01-01T01:00:00Z'} : {}),
    ...(i === 9 ? {reply_to:'m0'} : {}),
  }));
  const state = {
    projects:[], agents:[{id:'root',name:'Root',role:'root',status:'idle'}], tasks:[], jobs:[], messages,
  };
  await page.route('**/api/state', route => route.fulfill({status:200,json:state}));
  await page.route('**/api/messages/read', route => {
    const found = spawnSync('jq',['-r','.message_ids[]'],{input:route.request().postData(),encoding:'utf8'});
    expect(found.status).toBe(0);
    for (const id of found.stdout.trim().split('\n')) reads.add(id);
    return route.fulfill({status:204});
  });
  await page.addInitScript(() => {
    Object.defineProperty(document,'hidden',{configurable:true,get:()=>!window.fixtureForeground});
  });
  await page.goto(serviceURL);
  await page.addStyleTag({content:'.message { min-height: 230px !important; }'});
  await page.locator('[data-message-id=m9]').getByRole('button',{name:'Go to replied message'}).click();
  await expect(page.locator('[data-message-id=m0]')).toBeInViewport();
  await page.evaluate(() => {
    window.fixtureForeground = true;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  const scroll = page.locator('#chat-scroll');
  await scroll.evaluate(element => {
    const target = element.querySelector('[data-message-id=m3]');
    element.scrollTop += target.getBoundingClientRect().top - element.getBoundingClientRect().top + 80;
  });
  await expect(page.locator('[data-message-id=m3]')).toBeInViewport();
  await expect.poll(() => reads.has('m3'), {timeout:3000}).toBe(true);
});
