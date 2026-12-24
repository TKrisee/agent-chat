---
name: web-pictures
description: "Apply when a part makes or changes a web page: how to open it in a browser here, click through it and take pictures for the chat."
---

# Opening a web page and taking pictures

Look at every page you make or try, at phone and computer size, and show it in the chat. Chrome itself doesn't start in the sandbox. Playwright's small browser does, with these settings:

1. Get it, in a folder of its own so that nothing of it lands in the project:

```sh
mkdir -p "$TMPDIR/pictures" && cd "$TMPDIR/pictures" && export PLAYWRIGHT_BROWSERS_PATH="$PWD/browsers" npm_config_cache="$PWD/npm"
npm init -y && npm i playwright && npx playwright install --only-shell chromium
```

2. Start it in one process, and open one page per start. A second page or context ends it, so start it again for each size. This is `shot.mjs` in that folder:

```js
import { chromium } from 'playwright';
for (const [name, width, height] of [['phone', 390, 844], ['computer', 1280, 800]]) {
  const browser = await chromium.launch({ args: ['--single-process', '--no-sandbox'] });
  const page = await browser.newPage({ viewport: { width, height }, deviceScaleFactor: 2 });
  await page.goto('http://127.0.0.1:5173'); // or file:///… for a page without a server
  await page.screenshot({ path: `${name}.png` });
  await browser.close();
}
```

   Run it with `cd "$TMPDIR/pictures" && PLAYWRIGHT_BROWSERS_PATH="$PWD/browsers" node shot.mjs`. A new command has forgotten the folder and the variable, so say both each time.
3. Click and type like a visitor does (`page.click`, `page.fill`) and take the picture after it, not only of the first view.
4. Look at the picture yourself before you attach it.

Where commands may run outside the sandbox, or a browser is offered as a tool, that is simpler: use it.
