import { test, expect } from './fixture.js';

test('Root upload sends an exact opt-in project, recovers a stopped project, and retains ID conflicts', async ({page, serviceURL}) => {
  await page.addInitScript(() => {
    const fetchBrowser = window.fetch;
    window.uploadForms = [];
    window.fetch = async (input, init) => {
      if (typeof input !== 'string' || input !== '/api/messages/upload') return fetchBrowser(input, init);
      const request = new Request(new URL(input, location.href), init);
      const form = await request.clone().formData();
      window.uploadForms.push([...form].map(([key, value]) => [key, typeof value === 'string' ? value : value.name]));
      return fetchBrowser(request);
    };
  });
  await page.goto(serviceURL);
  const composer = page.getByLabel('Message Root');
  await composer.fill('Start project artwork: Review reference artwork');
  await composer.press('Enter');
  await expect(page.locator('[data-project="artwork"]')).toBeVisible({timeout:20000});

  const picker = page.getByLabel('Forward files through Root to');
  const upload = async name => {
    await page.locator('#file-input').setInputFiles({name, mimeType:'text/plain', buffer:Buffer.from('Original reference')});
    await expect(picker).toHaveValue('');
  };
  const submit = async (text, status) => {
    const response = page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/messages/upload');
    await composer.fill(text);
    await composer.press('Enter');
    const actual = await response;
    const entries = await page.evaluate(() => window.uploadForms.at(-1));
    expect(actual.status()).toBe(status);
    expect(actual.request().headers()['content-type']).toContain('multipart/form-data; boundary=');
    expect(entries).toContainEqual(['text', text]);
    return Object.fromEntries(entries);
  };

  await expect(picker).toHaveCount(0);
  await upload('private.txt');
  const privateUpload = await submit('Keep this reference private.', 201);
  expect(privateUpload).toMatchObject({recipient:'root', files:'private.txt'});
  expect(privateUpload).not.toHaveProperty('handoff_project');
  await expect(page.getByRole('article').filter({hasText:'private.txt'})).toBeVisible();
  await expect(picker).toHaveCount(0);

  await upload('evidence.txt');
  await picker.selectOption('artwork');
  const scoped = await submit('Forward the attached original evidence.', 201);
  expect(scoped).toMatchObject({recipient:'root', files:'evidence.txt', handoff_project:'artwork'});
  expect(scoped).not.toHaveProperty('project_id');
  await expect(page.getByRole('article').filter({hasText:'evidence.txt'})).toBeVisible();

  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aLuoAAAAASUVORK5CYII=', 'base64');
  const originals = Array.from({length:17}, (_, i) => ({
    name:`limit-${i + 1}.png`, mimeType:'image/png', buffer:png,
  }));
  const files = page.getByRole('region', {name:'Attachments'});
  await page.locator('#file-input').setInputFiles(originals);
  await picker.selectOption('artwork');
  const overBudget = await submit('Forward these original references.', 413);
  expect(overBudget.handoff_project).toBe('artwork');
  await expect(page.getByRole('alert').filter({hasText:'Split larger sets into separate messages.'})).toBeVisible();
  expect(await page.evaluate(() => sessionStorage.getItem('pending-id:root'))).toBeNull();
  await expect(composer).toHaveValue('Forward these original references.');
  await expect(picker).toHaveValue('artwork');
  await expect(files.locator('.file-card')).toHaveCount(17);
  await files.getByRole('button', {name:'Remove limit-17.png'}).click();
  await expect(files.locator('.file-card')).toHaveCount(16);
  const retry = await submit('Forward these original references.', 201);
  expect(retry.id).not.toBe(overBudget.id);
  expect(retry.handoff_project).toBe('artwork');
  const sentNames = (await page.evaluate(() => window.uploadForms.at(-1)))
    .filter(([key]) => key === 'files').map(([, name]) => name);
  expect(sentNames).toEqual(originals.slice(0, 16).map(file => file.name));
  await expect(page.getByRole('article').filter({hasText:'limit-16.png'})).toBeVisible();

  await upload('retry.txt');
  await picker.selectOption('artwork');
  await page.route('**/api/messages/upload', async route => {
    const stopped = await page.request.post(serviceURL+'/api/projects/artwork/stop');
    expect(stopped.ok()).toBe(true);
    await route.continue();
  }, {times:1});
  const stopped = await submit('Keep this file available if the project stops.', 422);
  expect(stopped.handoff_project).toBe('artwork');
  await expect(page.getByRole('alert').filter({hasText:'The project is unavailable.'})).toBeVisible();
  await expect(composer).toHaveValue('Keep this file available if the project stops.');
  await expect(page.getByRole('region',{name:'Attachments'}).getByText('retry.txt')).toBeVisible();
  await picker.selectOption('');
  const recovered = await submit('Keep this file available if the project stops.', 201);
  expect(recovered).toMatchObject({recipient:'root', files:'retry.txt'});
  expect(recovered.id).not.toBe(stopped.id);
  expect(recovered).not.toHaveProperty('handoff_project');
  await expect(page.locator(`[data-message-id="${recovered.id}"]`).getByRole('button',{name:'Preview retry.txt',exact:true})).toBeVisible();

  await page.request.post(serviceURL+'/api/projects/artwork/resume');
  await expect(page.locator('[data-project="artwork"]').getByText('running')).toBeVisible();
  await upload('collision.txt');
  await picker.selectOption('artwork');
  await page.route('**/api/messages/upload', async route => {
    const id = await page.evaluate(() => Object.fromEntries(window.uploadForms.at(-1)).id);
    const occupied = await page.request.post(serviceURL+'/api/messages/upload', {
      multipart:{id, recipient:'root', text:'This ID belongs to another request.'},
    });
    expect(occupied.status()).toBe(201);
    await route.continue();
  }, {times:1});
  const collision = await submit('Do not silently reissue this upload.', 409);
  expect(collision.handoff_project).toBe('artwork');
  await expect(page.getByText('The message could not be retried because its ID conflicts with another request.')).toHaveCount(1);
  await expect(picker).toBeDisabled();
  await expect(page.getByRole('region',{name:'Attachments'}).getByText('collision.txt')).toBeVisible();
});
