import { test, expect } from './fixture.js';

test('a long team scrolls in its sidebar without pushing the chat below the viewport', async ({page, serviceURL}) => {
  const agents = Array.from({length:30}, (_,i) => `{"id":"worker-${i}","name":"Worker ${i}","role":"worker","project_id":"atlas","status":"idle"}`).join(',');
  const messages = Array.from({length:30}, (_,i) => `{"id":"m${i}","room_id":"group:atlas","sender":"worker-0","recipient":"group:atlas","project_id":"atlas","role":"worker","text":"Message ${i}","at":"2026-01-01T00:00:00Z"}`).join(',');
  const state = `{"projects":[{"id":"atlas","name":"Atlas","po_id":"po","status":"running"}],"agents":[{"id":"root","name":"Root","role":"root","project_id":"","status":"idle"},{"id":"po","name":"PO","role":"po","project_id":"atlas","status":"idle"},${agents}],"tasks":[],"jobs":[],"approvals":[],"messages":[${messages}]}`;
  await page.route('**/api/state', route => route.fulfill({status:200,contentType:'application/json',body:state}));
  await page.setViewportSize({width:1200,height:700});
  await page.goto(serviceURL+'/atlas');
  await expect(page.locator('#chat-scroll')).toBeVisible();
  const geometry=()=>page.evaluate(()=>({viewport:innerHeight, document:document.documentElement.scrollHeight, composer:document.querySelector('.composer').getBoundingClientRect().bottom, sidebar:document.querySelector('.sidebar').scrollHeight, sidebarHeight:document.querySelector('.sidebar').clientHeight}));
  await expect.poll(async()=>Math.abs((await geometry()).composer-(await geometry()).viewport)).toBeLessThan(3);
  const desktop=await geometry();
  expect(desktop.document).toBeLessThanOrEqual(desktop.viewport+1);
  expect(desktop.sidebar).toBeGreaterThan(desktop.sidebarHeight);
  await page.locator('#chat-scroll').evaluate(el=>el.scrollTop=el.scrollHeight);
  await expect.poll(()=>page.locator('#chat-scroll').evaluate(el=>el.scrollHeight-el.clientHeight-el.scrollTop)).toBeLessThan(3);
  await page.goto(serviceURL+'/settings/usage');
  await expect(page.locator('.settings-page')).toBeVisible();
  expect(await page.evaluate(()=>document.documentElement.scrollHeight-innerHeight)).toBeLessThanOrEqual(1);
  await page.goto(serviceURL+'/atlas');
  await page.setViewportSize({width:390,height:620});
  await expect.poll(async()=>Math.abs((await geometry()).composer-(await geometry()).viewport)).toBeLessThan(3);
  expect((await geometry()).document).toBeLessThanOrEqual(621);
});
