import { test, expect } from './fixture.js';

async function observeToggle(page, id) {
  return page.evaluate(async (buttonID) => {
    await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
    const button=document.getElementById(buttonID);
    const icon=button.querySelector('.toggle-chevron');
    const before=getComputedStyle(icon).transform;
    const wasOpen=button.getAttribute('aria-expanded')==='true';
    let transition='missing';
    icon.addEventListener('transitionend',event=>{
      if(event.target===icon && event.propertyName==='transform')transition=event.propertyName;
    });
    button.click();
    // Flush the changed style while the original icon is still attached.
    // Wait for this actual transform animation, not an arbitrary timer.
    getComputedStyle(icon).transform;
    const animation=icon.getAnimations().find(item=>item.transitionProperty==='transform');
    if(animation){
      await animation.finished.catch(()=>{transition='cancelled';});
      // Chromium delivers CSS transitionend after resolving Animation.finished.
      await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
    }
    return {before,after:getComputedStyle(icon).transform,transition,sameNode:document.getElementById(buttonID)===button,
      expanded:button.getAttribute('aria-expanded')==='true',wasOpen,label:button.getAttribute('aria-label'),title:button.title};
  },id);
}

test('left panel mirrors the right transition in both directions and keeps drawer navigation',async ({page,serviceURL})=>{
  await page.emulateMedia({reducedMotion:'no-preference'});
  const questions=page.waitForResponse(response=>response.url().endsWith('/api/product-questions') && response.ok());
  await page.goto(serviceURL+'/root');
  await questions;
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
      expect(result.transition,`transition for ${id} from ${result.wasOpen?'open':'closed'}`).toBe('transform');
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

test('background usage refresh preserves both live panel animations and the decision badge', async ({page,serviceURL}) => {
  await page.emulateMedia({reducedMotion:'no-preference'});
  await page.addInitScript(()=>localStorage.setItem('agent-chat.work-panel','hidden'));
  let releaseUsage;
  const usageGate=new Promise(resolve=>{releaseUsage=resolve;});
  await page.route('**/api/usage',async route=>{
    await usageGate;
    await route.fulfill({status:200,headers:{
      'X-AgentChat-Usage-State':'known',
      'X-AgentChat-Weekly-Remaining':'68',
      'X-AgentChat-Guard-Warn':'20',
      'X-AgentChat-Guard-Reserve':'10',
      'X-AgentChat-Guard-Enabled':'true',
    }});
  });
  await page.route('**/api/product-questions',route=>route.fulfill({json:[
    {message_id:'11111111-1111-4111-8111-111111111111',sender:'root',room_id:'dm:operator:root',title:'Fixture question'},
  ]}));
  try {
    await page.goto(serviceURL+'/root');
    await expect(page.locator('#work-toggle .decision-badge')).toHaveText(/1 decision waiting/);
    await page.addStyleTag({content:'.channel-header .toggle-chevron { transition-duration: 2s !important; }'});
    const starts=await page.evaluate(()=>{
      const badge=document.querySelector('#work-toggle .decision-badge');
      const controls=['rail-toggle','work-toggle'].map(id=>{
        const button=document.getElementById(id);
        const icon=button.querySelector('.toggle-chevron');
        const before=getComputedStyle(icon).transform;
        const expanded=button.getAttribute('aria-expanded');
        button.click();
        const animation=icon.getAnimations().find(item=>item.transitionProperty==='transform');
        return {id,button,icon,before,expanded,animation,finished:animation?.finished.then(()=>true,()=>false)};
      });
      window.panelRefreshProbe={controls,badge};
      return controls.map(control=>Boolean(control.animation));
    });
    expect(starts).toEqual([true,true]);
    releaseUsage();
    await expect(page.locator('#weekly-control')).toHaveAttribute('aria-label',/68% left/);
    const results=await page.evaluate(async ()=>{
      const {controls,badge}=window.panelRefreshProbe;
      return Promise.all(controls.map(async ({id,button,icon,before,expanded,finished})=>({
        finished:await finished,
        sameButton:document.getElementById(id)===button,
        sameIcon:document.querySelector(`#${id} .toggle-chevron`)===icon,
        sameBadge:document.querySelector('#work-toggle .decision-badge')===badge,
        changedTransform:getComputedStyle(icon).transform!==before,
        changedExpanded:button.getAttribute('aria-expanded')!==expanded,
      })));
    });
    for(const result of results){
      expect(result).toEqual({finished:true,sameButton:true,sameIcon:true,sameBadge:true,changedTransform:true,changedExpanded:true});
    }
  } finally {releaseUsage();}
});
