import { test, expect } from './fixture.js';

async function observeToggle(page, id) {
  return page.evaluate(async (buttonID) => {
    const button=document.getElementById(buttonID);
    const icon=button.querySelector('.toggle-chevron');
    const before=getComputedStyle(icon).transform;
    const wasOpen=button.getAttribute('aria-expanded')==='true';
    const transition=await new Promise(resolve=>{
      const timer=setTimeout(()=>resolve('missing'),750);
      icon.addEventListener('transitionend',event=>{
        clearTimeout(timer);
        resolve(event.propertyName);
      },{once:true});
      button.click();
    });
    return {before,after:getComputedStyle(icon).transform,transition,sameNode:document.getElementById(buttonID)===button,
      expanded:button.getAttribute('aria-expanded')==='true',wasOpen,label:button.getAttribute('aria-label'),title:button.title};
  },id);
}

test('left panel mirrors the right transition in both directions and keeps drawer navigation',async ({page,serviceURL})=>{
  await page.goto(serviceURL+'/root');
  const left=page.locator('#rail-toggle');
  const right=page.locator('#work-toggle');
  await expect(left).toBeVisible();
  await expect(right).toBeVisible();
  const leftMirror=await left.locator('svg').evaluate(node=>new DOMMatrix(getComputedStyle(node).transform).a);
  const rightMirror=await right.locator('svg').evaluate(node=>new DOMMatrix(getComputedStyle(node).transform).a);
  expect(leftMirror).toBe(-rightMirror);
  for(const id of ['work-toggle','rail-toggle']){
    for(let i=0;i<2;i++){
      const result=await observeToggle(page,id);
      expect(result.transition).toBe('transform');
      expect(result.before).not.toBe(result.after);
      expect(result.sameNode).toBe(true);
      expect(result.expanded).not.toBe(result.wasOpen);
      expect(result.title).toBe(result.label);
    }
  }
  await page.getByRole('link',{name:'Debug',exact:true}).click();
  await expect(page.getByRole('heading',{name:'Debug',exact:true})).toBeVisible();
  for(let i=0;i<2;i++){
    const result=await observeToggle(page,'rail-toggle');
    expect(result.transition).toBe('transform');
    expect(result.sameNode).toBe(true);
  }
  await page.setViewportSize({width:390,height:820});
  await expect(left).toHaveAttribute('aria-expanded','false');
  for(const expanded of [true,false]){
    const result=await observeToggle(page,'rail-toggle');
    expect(result.transition).toBe('transform');
    expect(result.sameNode).toBe(true);
    expect(result.expanded).toBe(expanded);
  }
  await page.emulateMedia({reducedMotion:'reduce'});
  await expect(left.locator('.toggle-chevron')).toHaveCSS('transition-duration','0s');
  await left.click();
  await expect(left).toHaveAttribute('aria-expanded','true');
  await page.getByRole('link',{name:/Root conversation/}).click();
  await expect(page.getByRole('heading',{name:'Root',exact:true})).toBeVisible();
  await expect(right.locator('.toggle-chevron')).toHaveCSS('transition-duration','0s');
});
