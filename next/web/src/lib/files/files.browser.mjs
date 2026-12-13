// npm run build; node src/lib/files/files.browser.mjs /path/to/playwright/index.mjs [screenshot-directory]
import assert from 'node:assert/strict';
import { resolve } from 'node:path';
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: '/usr/bin/chromium', args: ['--no-sandbox'] });
const at = '2026-12-10T16:20:00Z', room = 'studio', folder = 'workflow-mini-chat';
const pattern = `${folder}/after-oled-desktop{,-draft,-tools}.png`;
const files = ['', '-draft', '-tools'].map(part => `after-oled-desktop${part}.png`);
const text = `**Ready for review.** Compare the three desktop versions:\n\n\`/box/shared/${pattern}\`\n\nAll exports: /box/shared/${folder}/`;
const entry = (name, dir = false) => ({ name, dir, size: 142800, modified: at });
const tree = {
  '': [entry(folder, true)],
  [folder]: [entry('archive', true), ...[...files, 'before.png', 'Print notes.md'].map(name => entry(name))],
  [`${folder}/archive`]: [entry('readme.md')],
  empty: [], literal: [entry('*.md'), entry('other.md')],
  large: Array.from({ length: 200 }, (_, i) => entry(`note-${i}.md`)),
};
const extra = ['workflow-mini-chat', `${folder}/*.png`, `${folder}/*absent*.png`, 'empty/', 'literal/*.md', 'large/', 'retry/', 'slow/'].map(path => `/box/shared/${path}`).join(' ') + ` \`/box/shared/${folder}/Print notes.md\` [the readme](file:///box/shared/${folder}/archive/readme.md) [passwords](file:///etc/passwd)`;
const turn = { id: 'turn', started: at, ended: at, outcome: 'completed', inputs: [], items: [{ id: 'item', turn: 'turn', kind: 'text', at, text }] };
const run = { run: 'export', room, session: 'root', name: 'Print review', version: 1, profiles: [], running: 1, failed: 0, done: 0, queued: 0, usage: {}, state: 'running', started: at };
const node = { run: run.run, key: 'render', seq: 1, label: 'Export layouts', agent: turn.id, kind: 'agent', usage: {}, state: 'running', started: at };
const fixture = {
  'workflow.status': { run, nodes: [node] },
  'workflow.node': { detail: `Export each desktop layout in /box/shared/${folder}/.` },
  'transcript.read': { turns: [turn] },
  'room.list': { rooms: [{ id: room, name: 'Studio', paused: false, created: at, lastRead: 1, waiting: [], questions: [], working: [], failed: 0, hostless: 0 }], seq: 1 },
  'device.scopes': { scopes: ['read', 'operate', 'admin'] },
  'session.list': { sessions: [{ id: 'root', name: 'root', parent: '', profile: 'astra', box: 'root-box', boxState: 'ready', computer: 'stopped', goal: '', lastRead: 1, hadJobs: false, startedAt: at }], seq: 1 },
  'events.list': { events: [{ seq: 1, id: 'file-post', at, room, type: 'post.created', from: { kind: 'session', session: 'root' }, body: { home: { kind: 'feed' }, text } }], names: {} },
  'workflow.list': { runs: [] }, 'op.list': { operations: [] }, 'question.list': { questions: [] }, 'goal.list': { goals: [] }, 'pr.list': { prs: [] }, 'host.list': { hosts: [] }, 'accounts.list': { accounts: [] }, 'accounts.quota': { accounts: [] },
};
try {
  for (const [width, height, theme] of [[1280, 850, 'light'], [390, 844, 'oled']]) {
    const phone = width < 500;
    const page = await browser.newPage({ viewport: { width, height }, hasTouch: phone, isMobile: phone, timezoneId: 'UTC', reducedMotion: 'reduce' });
    page.setDefaultTimeout(5000);
    const png = Buffer.from(await page.evaluate(() => {
      const canvas = document.createElement('canvas');
      canvas.width = 860; canvas.height = 520;
      const ctx = canvas.getContext('2d');
      ctx.fillStyle = '#121b27'; ctx.fillRect(0, 0, 860, 520);
      ctx.fillStyle = '#ffffff'; ctx.font = 'bold 25px sans-serif'; ctx.fillText('Print review', 46, 64);
      ctx.fillStyle = '#b4c3d6'; ctx.font = '20px sans-serif'; ctx.fillText('How many pages are ready?', 46, 160);
      ctx.fillStyle = '#95e1c1'; ctx.fillText('Draft', 46, 244);
      ctx.fillStyle = '#ffffff'; ctx.fillText('All 24 pages are ready. I’ll double-check the margins before export.', 46, 284);
      ctx.strokeStyle = '#435266'; ctx.strokeRect(46, 412, 768, 64);
      ctx.fillStyle = '#b4c3d6'; ctx.fillText('Message the reviewer', 70, 452);
      return canvas.toDataURL().split(',')[1];
    }), 'base64');
    const errors = [];
    page.on('pageerror', error => errors.push(String(error)));
    await page.addInitScript(theme => localStorage.setItem('dyna.theme', theme), theme);
    // The app reads workflows once the event stream says hello. This stream says only that, and stays open.
    await page.addInitScript(() => {
      window.EventSource = class extends EventTarget {
        constructor() { super(); queueMicrotask(() => this.dispatchEvent(new MessageEvent('hello', { data: '{"build":"files-fixture","roomUnion":true}' }))); }
        close() {}
      };
    });
    let extraCases = false, retries = 0;
    const delayed = Promise.withResolvers();
    const trees = [];
    await page.route('**/*', route => {
      const { pathname, searchParams } = new URL(route.request().url());
      const path = searchParams.get('path');
      if (pathname.endsWith('/shared/tree')) {
        trees.push(path);
        if (path === 'slow') return delayed.promise.then(() => route.fulfill({ json: { entries: tree[folder] } }));
        if (path === 'retry') return retries++ ? route.fulfill({ json: { entries: [] } }) : route.fulfill({ status: 500 });
        return route.fulfill({ json: { entries: tree[path] } });
      }
      if (pathname === '/v1/events.list' && extraCases) {
        const [post] = fixture['events.list'].events;
        return route.fulfill({ json: { events: [{...post, body: { ...post.body, text: extra }}], names: {} } });
      }
      if (pathname.endsWith('/shared/file')) {
        if (path.endsWith('.png')) return route.fulfill({ body: png, contentType: 'image/png' });
        if (tree[path]) return route.fulfill({ status: 400 });
        if (path.endsWith('.md')) return route.fulfill({ body: '# Print notes', contentType: 'text/markdown' });
        return route.fulfill({ status: 404 });
      }
      if (pathname === '/v1/events') return route.fulfill({ status: 204 });
      if (pathname.startsWith('/v1/')) return route.fulfill({ json: fixture[pathname.slice(4)] ?? {} });
      return route.fulfill({ path: resolve('dist', pathname.startsWith('/assets/') ? pathname.slice(1) : 'index.html') });
    });
    const shot = async name => {
      if (!process.argv[3]) return;
      await page.mouse.move(1, 1);
      await page.evaluate(() => document.fonts.ready);
      await page.screenshot({ path: `${process.argv[3]}/${name}-${theme}.png` });
    };
    await page.goto(`http://localhost/r/${room}`);
    await page.locator('a[data-shared-path]').first().waitFor();
    const link = path => page.locator(`a[data-shared-path="${path}"]`).first();
    const list = page.getByRole('dialog', { name: 'Shared files' });
    const preview = page.getByRole('dialog', { name: 'Media viewer' });
    const button = (name, scope = list) => scope.getByRole('button', { name, exact: true });
    const row = name => list.locator(`button[title="${name}"]`);
    await shot('after');
    await link(pattern).click();
    await row(files[1]).waitFor();
    assert.deepEqual(await list.locator('.name').allTextContents(), files);
    assert.deepEqual(trees, [folder], 'a pattern reads one directory, not one request per alternative');
    await shot('after-list');
    await page.keyboard.press('ArrowDown');
    await page.waitForFunction(name => document.activeElement.title === name, files[0]);
    await page.keyboard.press('Enter');
    await preview.getByRole('img', {name: files[0]}).waitFor();
    await page.keyboard.press('ArrowRight');
    await preview.getByRole('img', {name: files[1]}).waitFor();
    assert.equal(await preview.getByRole('link', {name:'Download'}).getAttribute('download'), files[1]);
    await shot('after-preview');
    await button('Back to files', preview).click();
    await page.waitForFunction(name => document.activeElement.title === name, files[1]);
    await button('Show all files').click();
    await row('archive').waitFor();
    await shot('after-folder');
    await row('archive').click();
    await row('readme.md').click();
    await preview.getByRole('heading', {name:'Print notes'}).waitFor();
    await button('Back to files', preview).click();
    await button(folder).click();
    await row('archive').waitFor();
    await button('Shared').click();
    await row(folder).click();
    await row('before.png').waitFor();
    await page.keyboard.press('Escape');
    await list.waitFor({state:'detached'});
    await link(`${folder}/`).click();
    await row('before.png').waitFor();
    await button('Close').click();
    extraCases = true;
    await page.reload();
    await link(folder).click();
    await row('archive').waitFor();
    await button('Close').click();
    await link(`${folder}/*.png`).click();
    await row('before.png').waitFor();
    assert.equal(await list.locator('.name').count(), 4);
    await button('Close').click();
    await link(`${folder}/*absent*.png`).click();
    await list.getByText('No matching files.', {exact:false}).waitFor();
    await button('Show all files').click();
    await row('archive').waitFor();
    await button('Close').click();
    await link('empty/').click();
    await list.getByText('This folder is empty.').waitFor();
    await button('Close').click();
    assert.equal(await page.getByText('passwords', { exact: true }).getAttribute('href'), null, 'a file URL outside the shared folder goes nowhere');
    for (const path of ['literal/*.md', `${folder}/Print notes.md`, `${folder}/archive/readme.md`]) {
      await link(path).click();
      await preview.getByRole('heading', {name:'Print notes'}).waitFor();
      assert.equal(await button('Back to files', preview).count(), 0, 'exact names open directly, including a literal star');
      await button('Close', preview).click();
    }
    await link('large/').click();
    await row('note-0.md').waitFor();
    assert.equal(await row('note-199.md').count(), 0, 'long listings are virtual');
    await page.keyboard.press('End');
    await page.waitForFunction(() => document.activeElement.title === 'note-199.md');
    await page.keyboard.press('Enter');
    await button('Back to files', preview).click();
    await page.waitForFunction(() => document.activeElement.title === 'note-199.md');
    await button('Close').click();
    await link('retry/').click();
    await button('Try again').click();
    await list.getByText('This folder is empty.').waitFor();
    await button('Close').click();
    await link('slow/').click();
    await list.getByText('Loading…').waitFor();
    await page.evaluate(() => {
      history.pushState(null, '', '/r/other');
      window.dispatchEvent(new PopStateEvent('popstate'));
    });
    await list.waitFor({state:'detached'});
    delayed.resolve();
    await page.goBack();
    await link('empty/').click();
    await list.getByText('This folder is empty.').waitFor();
    await button('Close').click();
    extraCases = false;
    await page.goto(`http://localhost/r/${room}/s/root`);
    await link(pattern).click();
    await row(files[2]).click();
    if (phone) await button('More options', preview).click();
    await button('Jump to post', preview).waitFor();
    await button('Show in folder', preview).click();
    await page.locator(`[data-shared-row="${folder}/${files[2]}"][aria-pressed=true]`).waitFor();
    const feed = `http://localhost/r/${room}`, graph = `${feed}/w/${run.run}`;
    for (const viaDock of [false, true]) {
      if (viaDock) {
        await page.route('**/v1/workflow.list', route => route.fulfill({ json: { runs: [run] } }));
        await page.goto(feed);
        await page.getByRole('region', { name: 'Work', exact: true }).getByRole('navigation', { name: 'Active workflows' }).getByRole('link', { name: /^Print review,/ }).click();
        await page.getByRole('button', { name: /^Export layouts,/ }).click();
      } else await page.goto(`${graph}?node=${node.key}`);
      const drawer = page.locator('.drawer');
      await drawer.getByText('Ready for review.', {exact:true}).waitFor();
      const agentLink = drawer.locator(`a[data-shared-path="${pattern}"]`);
      await agentLink.waitFor();
      if (!viaDock) await shot('after-agent');
      await agentLink.click();
      await row(files[0]).click();
      if (phone) await button('More options', preview).click();
      assert.equal(await button('Jump to post', preview).count(), 0, 'an agent message is not a post in the underlying thread');
      await button('Show in folder', preview).click();
      await page.locator(`[data-shared-row="${folder}/${files[0]}"][aria-pressed=true]`).waitFor();
      await drawer.waitFor({state:'detached'});
      await page.goBack();
      await agentLink.waitFor();
      // After Show in folder remounts the graph, Back still closes the node, then the graph.
      const back = page.locator('.graph').getByRole('button', { name: 'Back', exact: true });
      await back.click();
      await page.waitForURL(graph);
      await back.click();
      await page.waitForURL(feed);
    }
    assert.deepEqual(errors, []);
    await page.close();
  }
} finally { await browser.close(); }
