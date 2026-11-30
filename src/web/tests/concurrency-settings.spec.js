import { test, expect } from './fixture.js';

test('parallel turn settings save and reset independently of the weekly limit', async ({page,serviceURL}) => {
  const writes=[];
  let guardWrites=0;
  let settings={capacity:4,default_capacity:4,configured:false};
  await page.route('**/api/usage/settings',route=>{
    guardWrites++;
    return route.fulfill({status:500});
  });
  await page.route('**/api/concurrency/settings',route=>{
    if(route.request().method()==='POST'){
      const capacity=new URLSearchParams(route.request().postData()).get('capacity');
      writes.push(capacity);
      if(writes.length===1)return route.fulfill({status:503});
      settings={capacity:Number(capacity)||4,default_capacity:4,configured:capacity!=='0'};
    }
    return route.fulfill({json:settings});
  });
  await page.setViewportSize({width:320,height:680});
  await page.goto(serviceURL+'/settings/usage');
  const section=page.getByRole('region',{name:'Parallel agent turns'});
  const limit=section.getByRole('spinbutton',{name:'Turn limit'});
  const save=section.getByRole('button',{name:'Save limit'});
  const reset=section.getByRole('button',{name:'Use startup default'});
  await expect(section.getByText('Current limit: 4 · Startup default: 4')).toBeVisible();
  await expect(limit).toHaveAccessibleDescription(/across Agent Chat.*Start with the startup default.*ready jobs are waiting for a slot.*model provider can handle more.*builds, tests, or local models.*one slot is reserved for Root or a project owner.*lets active turns finish/);
  await expect(section.getByText(/Raise it when ready jobs are waiting/)).toBeVisible();
  await expect(reset).toBeDisabled();
  expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);

  await limit.fill('33');
  await limit.press('Enter');
  expect(await limit.evaluate(input=>input.validity.rangeOverflow)).toBe(true);
  expect(writes).toEqual([]);

  await limit.fill('8');
  await page.getByRole('tab',{name:'Updates'}).click();
  await page.getByRole('tab',{name:'Usage limits'}).click();
  await expect(limit).toHaveValue('8');
  await limit.focus();
  await limit.press('Tab');
  await expect(save).toBeFocused();
  await save.press('Enter');
  await expect(section.getByRole('alert')).toHaveText('Could not save the turn limit. Try again.');
  await expect(save).toBeFocused();
  await expect(limit).toHaveValue('8');
  await expect(section.getByText('Current limit: 4 · Startup default: 4')).toBeVisible();
  await save.click();
  await expect(section.getByRole('status')).toHaveText('Turn limit saved.');
  await expect(section.getByText('Current limit: 8 · Startup default: 4')).toBeVisible();
  await reset.click();
  await expect(section.getByRole('status')).toHaveText('Startup default restored.');
  await expect(section.getByText('Current limit: 4 · Startup default: 4')).toBeVisible();
  await expect(limit).toHaveValue('');
  await expect(reset).toBeDisabled();
  expect(writes).toEqual(['8','8','0']);
  expect(guardWrites).toBe(0);
});

test('parallel turn settings retry a load failure and stay hidden on older services', async ({page,serviceURL}) => {
  let older=false, attempts=0;
  await page.route('**/api/concurrency/settings',route=>{
    attempts++;
    if(older)return route.fulfill({status:404});
    if(attempts===1)return route.fulfill({status:503});
    return route.fulfill({json:{capacity:4,default_capacity:4,configured:false}});
  });
  await page.goto(serviceURL+'/settings/usage');
  const section=page.getByRole('region',{name:'Parallel agent turns'});
  await expect(section.getByRole('alert')).toHaveText('Could not load parallel turn settings.');
  await expect(section.getByRole('spinbutton')).toHaveCount(0);
  await section.getByRole('button',{name:'Retry',exact:true}).click();
  await expect(section.getByRole('spinbutton',{name:'Turn limit'})).toBeVisible();

  older=true;
  await page.reload();
  await expect.poll(()=>attempts).toBe(3);
  await expect(section).toBeHidden();
  await expect(page.getByRole('heading',{name:'Codex weekly allowance'})).toBeVisible();
});
