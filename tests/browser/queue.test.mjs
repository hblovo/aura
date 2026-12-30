import assert from 'node:assert/strict';
import { createInterface } from 'node:readline';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdir, mkdtemp, readdir, readFile, rename, rm, writeFile } from 'node:fs/promises';
import http from 'node:http';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { chromium, webkit } from 'playwright';

// macOS 的 WebKit 默认使用 Option+Tab 将焦点移到下一个按钮。
const nextControlKey = process.platform === 'darwin' && process.env.AURA_BROWSER === 'webkit' ? 'Alt+Tab' : 'Tab';

// 可控步进的本地 OpenAI SSE 模拟服务，按请求序号精准阻塞与放行。
async function startControlledOpenAI(t, { toolCallOnRequest = 0 } = {}) {
  const requests = [];
  const holdSet = new Set();
  const enteredResolvers = new Map();
  const releaseResolvers = new Map();

  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : {};
    requests.push(body);
    const reqNum = requests.length;

    if (enteredResolvers.has(reqNum)) {
      enteredResolvers.get(reqNum)(body);
      enteredResolvers.delete(reqNum);
    }
    if (holdSet.has(reqNum)) {
      await new Promise(resolve => { releaseResolvers.set(reqNum, resolve); });
      holdSet.delete(reqNum);
    }

    const sendSSE = (chunksList) => {
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      let out = '';
      for (const c of chunksList) out += `data: ${JSON.stringify(c)}\n\n`;
      out += 'data: [DONE]\n\n';
      res.end(out);
    };

    if (reqNum === toolCallOnRequest) {
      const tc = {
        id: 'chatcmpl-tc-' + reqNum,
        object: 'chat.completion.chunk',
        choices: [{
          index: 0,
          delta: {
            role: 'assistant',
            tool_calls: [{
              index: 0,
              id: 'call_queue_1',
              type: 'function',
              function: { name: 'list_dir', arguments: '{"path":"."}' },
            }],
          },
          finish_reason: null,
        }],
      };
      const done = {
        id: 'chatcmpl-tc-' + reqNum,
        object: 'chat.completion.chunk',
        choices: [{ index: 0, delta: {}, finish_reason: 'tool_calls' }],
      };
      sendSSE([tc, done]);
      return;
    }

    const text = `reply-#${reqNum}`;
    if (body.stream) {
      sendSSE([
        { id: 'chatcmpl-' + reqNum, object: 'chat.completion.chunk', choices: [{ index: 0, delta: { role: 'assistant', content: text }, finish_reason: null }] },
        { id: 'chatcmpl-' + reqNum, object: 'chat.completion.chunk', choices: [{ index: 0, delta: {}, finish_reason: 'stop' }] },
      ]);
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({
      id: 'chatcmpl-' + reqNum,
      object: 'chat.completion',
      choices: [{ index: 0, message: { role: 'assistant', content: text }, finish_reason: 'stop' }],
    }));
  });

  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => {
    for (const r of releaseResolvers.values()) r();
    releaseResolvers.clear();
    return new Promise(resolve => server.close(resolve));
  });

  return {
    url: `http://127.0.0.1:${server.address().port}/v1`,
    getRequests: () => requests,
    hold(reqNum) {
      holdSet.add(reqNum);
      return new Promise(resolve => { enteredResolvers.set(reqNum, resolve); });
    },
    release(reqNum) {
      holdSet.delete(reqNum);
      const r = releaseResolvers.get(reqNum);
      if (r) {
        releaseResolvers.delete(reqNum);
        r();
      }
    },
    releaseAll() {
      holdSet.clear();
      for (const r of releaseResolvers.values()) r();
      releaseResolvers.clear();
    },
  };
}

async function launchQueueHost(t, openAIUrl) {
  const root = fileURLToPath(new URL('../../', import.meta.url));
  const dir = await mkdtemp(path.join(tmpdir(), 'aura-queue-'));
  let host = null;
  let browser = null;
  // node:test 按 FIFO 顺序执行 t.after，必须在同一个清理钩子里先关浏览器、等 aura serve 完全退出，再删临时目录，避免 ENOTEMPTY。
  t.after(async () => {
    if (browser) {
      await browser.close().catch(() => {});
    }
    if (host && host.exitCode === null && host.signalCode === null) {
      const exited = once(host, 'exit');
      host.kill('SIGTERM');
      await exited;
    }
    await rm(dir, { recursive: true, force: true });
  });
  const bin = process.env.AURA_TEST_BINARY || path.join(dir, 'aura');
  if (!process.env.AURA_TEST_BINARY) execFileSync('go', ['build', '-o', bin, './cmd/aura'], { cwd: root });

  const listener = createServer().listen(0, '127.0.0.1');
  await once(listener, 'listening');
  const addr = '127.0.0.1:' + listener.address().port;
  await new Promise(resolve => listener.close(resolve));
  const url = 'http://' + addr;
  async function startHost() {
    host = spawn(bin, ['serve', '--addr', addr, ...(openAIUrl ? ['--no-local-auth'] : [])], {
      cwd: dir,
      env: {
        ...process.env,
        HOME: dir,
        AURA_CONFIG_DIR: path.join(dir, 'config'),
        XDG_CONFIG_HOME: dir,
        AURA_API_KEY: openAIUrl ? 'test-queue-key' : '',
        AURA_BASE_URL: openAIUrl,
        AURA_MODEL: 'mock-queue-model',
      },
      stdio: 'ignore',
    });
    for (let retry = 0; retry < 100; retry++) {
      if ((await fetch(url + '/api/v1/health').catch(() => null))?.ok) return;
      await delay(50);
    }
    throw new Error('aura serve failed to become healthy');
  }
  async function restart(signal = 'SIGTERM') {
    if (host && host.exitCode === null && host.signalCode === null) {
      const exited = once(host, 'exit');
      host.kill(signal);
      await exited;
    }
    await startHost();
  }
  await startHost();
  browser = process.env.AURA_BROWSER === 'webkit' ? await webkit.launch()
    : await chromium.launch({ executablePath: process.env.AURA_CHROMIUM_PATH });
  return { url, dir, browser, restart, bin };
}

test('一期：双端队列编辑、撤回、草稿与附件独立保留及刷新同步', async t => {
  const mockAI = await startControlledOpenAI(t);
  t.after(() => mockAI.releaseAll());
  const { url, browser } = await launchQueueHost(t, mockAI.url);

  const conv = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '双端队列' }),
  })).json();

  const mobile = await browser.newPage({ viewport: { width: 390, height: 830 }, isMobile: true, hasTouch: true });
  const desktop = await browser.newPage({ viewport: { width: 1280, height: 830 } });
  t.after(() => Promise.all([mobile.close(), desktop.close()]));
  mobile.setDefaultTimeout(6000);
  desktop.setDefaultTimeout(6000);
  const errors = [];
  mobile.on('pageerror', e => errors.push('mobile: ' + e.message));
  desktop.on('pageerror', e => errors.push('desktop: ' + e.message));

  await Promise.all([mobile.goto(url), desktop.goto(url)]);
  await mobile.waitForFunction(() => document.querySelector('#crumb').textContent === '双端队列');
  await desktop.waitForFunction(() => document.querySelector('#crumb').textContent === '双端队列');

  // 阻塞第 1 轮。
  const turn1Entered = mockAI.hold(1);
  await mobile.getByRole('textbox', { name: '消息', exact: true }).fill('第一轮阻塞');
  await mobile.getByRole('button', { name: '发送消息', exact: true }).tap();
  await turn1Entered;

  // 手机依次排队 A、B（带 spec.txt 附件）、C。
  await mobile.locator('#mode').selectOption('normal');
  const mInput = mobile.getByRole('textbox', { name: '消息', exact: true });
  const mSend = mobile.getByRole('button', { name: '发送消息', exact: true });
  await mInput.fill('任务 A');
  await mSend.tap();
  await mobile.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await mobile.locator('#attachmentPicker').setInputFiles({
    name: 'spec.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('SPEC_CONTENT_BYTES'),
  });
  await mInput.fill('任务 B');
  await mSend.tap();
  await mobile.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await mInput.fill('任务 C');
  await mSend.tap();
  await mobile.waitForFunction(() => document.querySelector('#promptInput').value === '');

  // 桌面先在主输入框写独立草稿并选择待上传文件，确保编辑队列不影响主输入框。
  const dInput = desktop.getByRole('textbox', { name: '消息', exact: true });
  await dInput.fill('桌面独立草稿');
  await desktop.locator('#attachmentPicker').setInputFiles({
    name: 'draft.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('DRAFT_FILE'),
  });

  // 桌面展开待处理 3，原位编辑 B -> B′ 并撤回 C。
  await desktop.locator('#pendingQueueToggle').getByText('待处理 3').waitFor();
  await desktop.locator('#pendingQueueToggle').click();
  const rowB = desktop.locator('.pq-item', { hasText: '任务 B' });
  await rowB.getByText('spec.txt').waitFor();
  await rowB.getByRole('button', { name: '编辑此待处理消息' }).click();
  const editBox = desktop.locator('.pq-edit-input');
  await editBox.fill('任务 B-已修改');
  await desktop.getByRole('button', { name: '保存修改' }).click();
  await desktop.locator('.pq-item', { hasText: '任务 B-已修改' }).waitFor();

  const rowC = desktop.locator('.pq-item', { hasText: '任务 C' });
  await rowC.getByRole('button', { name: '撤回此待处理消息' }).click();
  await rowC.getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await desktop.locator('#pendingQueueToggle').getByText('待处理 2').waitFor();

  // 桌面主输入框草稿与已选附件保持原样。
  assert.equal(await dInput.inputValue(), '桌面独立草稿');
  await desktop.locator('#attachmentDraft').getByText('draft.txt').waitFor();

  // 手机立即同步，刷新后仍看到 A 与 B-已修改。
  await mobile.locator('#pendingQueueToggle').getByText('待处理 2').waitFor();
  await mobile.reload();
  await mobile.locator('#pendingQueueToggle').getByText('待处理 2').waitFor();
  await mobile.locator('#pendingQueueToggle').click();
  const mobileTexts = await mobile.locator('.pq-item .pq-text').allTextContents();
  assert.deepEqual(mobileTexts, ['任务 A', '任务 B-已修改']);

  // 释放阻塞，验证模型按顺序依次收到「任务 A」与「任务 B-已修改」，不收到「任务 C」，且附件字节一致。
  mockAI.release(1);
  await desktop.locator('#timeline').getByText('reply-#3').waitFor();
  const snap = await (await fetch(url + '/api/v1/conversations/' + conv.id)).json();
  const userMsgs = snap.items.filter(i => i.message?.role === 'user');
  assert.deepEqual(userMsgs.map(i => i.message.text), ['第一轮阻塞', '任务 A', '任务 B-已修改']);
  const att = userMsgs[2].message.attachments?.[0];
  assert.ok(att?.id, 'edited message must preserve attachment');
  const attBody = await (await fetch(`${url}/api/v1/conversations/${conv.id}/attachments/${att.id}`)).text();
  assert.equal(attBody, 'SPEC_CONTENT_BYTES');

  // 桌面保留的主草稿与附件仍可正常发送。
  await desktop.getByRole('button', { name: '发送消息', exact: true }).click();
  await desktop.locator('#timeline').getByText('reply-#4').waitFor();
  assert.deepEqual(errors, []);
});

test('一期：多端编辑冲突、已离开队列复制文本、触屏编辑与键盘 Esc 焦点', async t => {
  const mockAI = await startControlledOpenAI(t);
  t.after(() => mockAI.releaseAll());
  const { url, browser } = await launchQueueHost(t, mockAI.url);

  const conv = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '冲突测试' }),
  })).json();
  await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '空会话' }),
  });

  const desktop = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  const peer = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  const mobile = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 390, height: 830 }, isMobile: true, hasTouch: true });
  t.after(() => Promise.all([desktop.close(), peer.close(), mobile.close()]));
  for (const p of [desktop, peer, mobile]) p.setDefaultTimeout(6000);
  const errors = [];
  for (const p of [desktop, peer, mobile]) p.on('pageerror', e => errors.push(e.message));

  await Promise.all([desktop.goto(url), peer.goto(url), mobile.goto(url)]);
  for (const p of [desktop, peer]) {
    await p.locator('#history button', { hasText: '冲突测试' }).click();
    await p.waitForFunction(() => document.querySelector('#crumb').textContent === '冲突测试');
  }
  await mobile.getByRole('button', { name: '会话侧栏', exact: true }).tap();
  await mobile.locator('#history button', { hasText: '冲突测试' }).click();
  await mobile.waitForFunction(() => document.querySelector('#crumb').textContent === '冲突测试');

  // 阻塞第 1 轮并排队 X、Y。
  const turn1Entered = mockAI.hold(1);
  await fetch(`${url}/api/v1/conversations/${conv.id}/messages`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text: '阻塞轮', mode: 'normal' }),
  });
  await turn1Entered;
  for (const txt of ['原始 X', '原始 Y']) {
    await fetch(`${url}/api/v1/conversations/${conv.id}/messages`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text: txt, mode: 'normal' }),
    });
  }

  // 1. 多端编辑同一条 X：desktop 与 peer 同时打开编辑，peer 先保存，desktop 保留本地修改并展示冲突选项。
  await desktop.locator('#pendingQueueToggle').click();
  await peer.locator('#pendingQueueToggle').click();
  await desktop.locator('.pq-item', { hasText: '原始 X' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').fill('桌面版 X');

  await peer.locator('.pq-item', { hasText: '原始 X' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await peer.locator('.pq-edit-input').fill('对端版 X');
  await peer.getByRole('button', { name: '保存修改' }).click();
  await peer.locator('.pq-item', { hasText: '对端版 X' }).waitFor();

  // desktop 看到冲突提示、最新正文与本地修改，并选择「基于新版重新保存」。
  await desktop.locator('.pq-conflict').getByText('对端版 X').waitFor();
  assert.equal(await desktop.locator('.pq-edit-input').inputValue(), '桌面版 X');
  await desktop.getByRole('button', { name: '基于新版重新保存' }).click();
  await desktop.locator('.pq-item', { hasText: '桌面版 X' }).waitFor();

  // 2. 正在编辑 Y 时对端撤回 Y：desktop 保留可复制的未保存文本，且不自动重发。
  await desktop.locator('.pq-item', { hasText: '原始 Y' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').fill('未保存的 Y 修改');
  await peer.locator('.pq-item', { hasText: '原始 Y' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await peer.locator('.pq-item', { hasText: '原始 Y' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await desktop.locator('.pq-conflict').getByText(/已离开待处理队列/).waitFor();
  await desktop.locator('.pq-conflict pre').getByText('未保存的 Y 修改').waitFor();
  await desktop.getByRole('button', { name: '关闭离线编辑区' }).click();

  // 3. 触屏编辑框回车换行 + IME 不提交 + 网络失败保留草稿。
  await mobile.locator('#pendingQueueToggle').click();
  await mobile.locator('.pq-item', { hasText: '桌面版 X' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  const mEdit = mobile.locator('.pq-edit-input');
  assert.equal(await mEdit.getAttribute('enterkeyhint'), 'enter');
  await mEdit.click();
  await mEdit.press('Enter');
  await mEdit.type('第二行');
  assert.equal(await mEdit.inputValue(), '桌面版 X\n第二行');
  await mEdit.evaluate(el => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }));
    const ev229 = new KeyboardEvent('keydown', { key: 'Enter', isComposing: false, bubbles: true, cancelable: true });
    Object.defineProperty(ev229, 'keyCode', { value: 229 });
    el.dispatchEvent(ev229);
  });
  await mobile.route('**/pending-inputs/*', route => route.abort('failed'));
  await mobile.getByRole('button', { name: '保存修改' }).click();
  await mobile.locator('.pq-error').getByText(/已重新核对服务端状态：修改尚未保存/).waitFor();
  assert.equal(await mEdit.inputValue(), '桌面版 X\n第二行');
  await mobile.unroute('**/pending-inputs/*');

  // 4. 桌面键盘 Esc 先取消行内编辑，再收起列表并回到开关按钮；撤回最后一条焦点回到主输入框。
  await desktop.locator('.pq-item', { hasText: '桌面版 X' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').press('Escape');
  assert.equal(await desktop.locator('#pendingQueueBody').isVisible(), true);
  await desktop.locator('#pendingQueue').press('Escape');
  assert.equal(await desktop.locator('#pendingQueueBody').isVisible(), false);
  assert.equal(await desktop.evaluate(() => document.activeElement?.id), 'pendingQueueToggle');

  await desktop.locator('#pendingQueueToggle').click();
  await desktop.locator('.pq-item', { hasText: '桌面版 X' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await desktop.locator('.pq-item', { hasText: '桌面版 X' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await desktop.waitForFunction(() => document.querySelector('#pendingQueue').hidden);
  assert.equal(await desktop.evaluate(() => document.activeElement?.id), 'promptInput');

  // 5. 切换会话后队列面板重置为空会话状态。
  await desktop.locator('#history button', { hasText: '空会话' }).click();
  await desktop.waitForFunction(() => document.querySelector('#crumb').textContent === '空会话');
  assert.equal(await desktop.locator('#pendingQueue').isVisible(), false);
  assert.deepEqual(errors, []);
});

test('二期：置顶「移到队首」与纯文本「加入本轮」端到端消费验证', async t => {
  // 第 1 次模型请求返回 list_dir 工具调用，使第 2 次请求前会调用 DrainSteer 消费本轮补充。
  const mockAI = await startControlledOpenAI(t, { toolCallOnRequest: 1 });
  t.after(() => mockAI.releaseAll());
  const { url, browser } = await launchQueueHost(t, mockAI.url);

  const conv = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '二期队列' }),
  })).json();

  const page = await browser.newPage({ viewport: { width: 1280, height: 830 } });
  t.after(() => page.close());
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(url);
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '二期队列');

  const step1Entered = mockAI.hold(1);
  const step2Entered = mockAI.hold(2);
  await page.getByRole('textbox', { name: '消息', exact: true }).fill('多步轮次');
  await page.getByRole('textbox', { name: '消息', exact: true }).press('Enter');
  await step1Entered;

  // 排队 P1（纯文本）、P2（带附件）、P3（纯文本）。
  await page.locator('#mode').selectOption('normal');
  const input = page.getByRole('textbox', { name: '消息', exact: true });
  await input.fill('普通 P1');
  await input.press('Enter');
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await page.locator('#attachmentPicker').setInputFiles({
    name: 'img.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('ATT_P2'),
  });
  await input.fill('带附件 P2');
  await input.press('Enter');
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await input.fill('普通 P3');
  await input.press('Enter');
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await page.locator('#pendingQueueToggle').getByText('待处理 3').waitFor();
  await page.locator('#pendingQueueToggle').click();

  // 带附件的 P2 不显示「加入本轮」按钮。
  const rowP2 = page.locator('.pq-item', { hasText: '带附件 P2' });
  assert.equal(await rowP2.getByRole('button', { name: '将此消息加入当前轮' }).count(), 0);

  // 置顶 P3 -> 顺序变为 [普通 P3, 普通 P1, 带附件 P2]，第 1 轮仍在运行。
  await page.locator('.pq-item', { hasText: '普通 P3' }).getByRole('button', { name: '将此消息移到队首' }).click();
  await page.waitForFunction(() => {
    const texts = Array.from(document.querySelectorAll('.pq-item .pq-text')).map(n => n.textContent);
    return texts[0] === '普通 P3' && texts[1] === '普通 P1' && texts[2] === '带附件 P2';
  });

  // 把 P1 加入本轮 -> 原子移入「补充本轮」分组。
  await page.locator('.pq-item', { hasText: '普通 P1' }).getByRole('button', { name: '将此消息加入当前轮' }).click();
  const steerGroup = page.locator('.pq-group', { hasText: '补充本轮' });
  await steerGroup.getByText('普通 P1').waitFor();

  // 释放 step 1 -> 工具执行完毕 -> step 2 消费「普通 P1」，此时队列剩余 2 条（P3、P2）。
  mockAI.release(1);
  await step2Entered;
  await page.locator('#pendingQueueToggle').getByText('待处理 2').waitFor();
  assert.equal(await page.locator('.pq-group', { hasText: '补充本轮' }).count(), 0);

  // 释放 step 2，等待 P3 和 P2 两轮全部执行完成。
  mockAI.release(2);
  await page.locator('#timeline').getByText('reply-#4').waitFor();

  // 核对模型实际收到的消息顺序：turn 1 包含「多步轮次」与「普通 P1」（仅交付一次），随后依次执行「普通 P3」和「带附件 P2」。
  const snap = await (await fetch(url + '/api/v1/conversations/' + conv.id)).json();
  const userTexts = snap.items.filter(i => i.message?.role === 'user').map(i => i.message.text);
  assert.deepEqual(userTexts, ['多步轮次', '普通 P1', '普通 P3', '带附件 P2']);
  assert.deepEqual(errors, []);
});

test('复核回归：旧版撤回保护、延迟保存不误关、非末条焦点保持与断网重同步', async t => {
  const mockAI = await startControlledOpenAI(t);
  t.after(() => mockAI.releaseAll());
  const { url, browser } = await launchQueueHost(t, mockAI.url);

  const conv = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '复核回归' }),
  })).json();

  const desktop = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  const peer = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  for (const p of [desktop, peer]) p.setDefaultTimeout(6000);
  const errors = [];
  for (const p of [desktop, peer]) p.on('pageerror', e => errors.push(e.message));

  await Promise.all([desktop.goto(url), peer.goto(url)]);
  for (const p of [desktop, peer]) {
    await p.waitForFunction(() => document.querySelector('#crumb').textContent === '复核回归');
  }

  // 阻塞第 1 轮并排队 A、B、C 三条消息。
  const turn1Entered = mockAI.hold(1);
  await fetch(`${url}/api/v1/conversations/${conv.id}/messages`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ text: '阻塞轮', mode: 'normal' }),
  });
  await turn1Entered;
  for (const txt of ['条目 A', '条目 B', '条目 C']) {
    await fetch(`${url}/api/v1/conversations/${conv.id}/messages`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text: txt, mode: 'normal' }),
    });
  }

  await Promise.all([
    desktop.locator('#pendingQueueToggle').getByText('待处理 3').waitFor(),
    peer.locator('#pendingQueueToggle').getByText('待处理 3').waitFor(),
  ]);
  await Promise.all([
    desktop.locator('#pendingQueueToggle').click(),
    peer.locator('#pendingQueueToggle').click(),
  ]);

  // 1. P1：旧版撤回确认保护（先测 WebSocket 推送自动取消旧确认，再测紧竞态下携带旧 If-Match 返回 412）。
  await desktop.locator('.pq-item', { hasText: '条目 A' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await desktop.locator('.pq-item', { hasText: '条目 A' }).getByRole('button', { name: '确认撤回此待处理消息' }).waitFor();

  await peer.locator('.pq-item', { hasText: '条目 A' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await peer.locator('.pq-edit-input').fill('条目 A-手机第2版');
  await peer.getByRole('button', { name: '保存修改' }).click();
  await desktop.locator('.pq-item', { hasText: '条目 A-手机第2版' }).waitFor();
  assert.equal(await desktop.getByRole('button', { name: '确认撤回此待处理消息' }).count(), 0);
  await desktop.locator('.pq-error').getByText(/已取消原撤回确认/).waitFor();

  // 紧竞态：桌面在版本 2 打开确认并点击确认撤回；在 DELETE 抵达服务端前对端已保存版本 3，验证发出 If-Match: "2" 并收到 412，版本 3 未被删除。
  const snapBeforeRace = await (await fetch(`${url}/api/v1/conversations/${conv.id}`)).json();
  const itemAId = snapBeforeRace.pending_inputs[0].id;
  assert.equal(snapBeforeRace.pending_inputs[0].revision, 2);

  await desktop.locator('.pq-item', { hasText: '条目 A-手机第2版' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  let seenDeleteIfMatch = '';
  let seenDeleteStatus = 0;
  const raceHandler = async route => {
    const req = route.request();
    if (req.method() !== 'DELETE') return route.continue();
    seenDeleteIfMatch = req.headers()['if-match'] || '';
    // 在 DELETE 真正落到服务端之前，把 A 升级到第 3 版。
    const patchRes = await fetch(`${url}/api/v1/conversations/${conv.id}/pending-inputs/${itemAId}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json', 'If-Match': '"2"' },
      body: JSON.stringify({ text: '条目 A-手机第3版' }),
    });
    assert.equal(patchRes.status, 204);
    const resp = await route.fetch();
    seenDeleteStatus = resp.status();
    await route.fulfill({ response: resp });
  };
  await desktop.route(`**/pending-inputs/${itemAId}`, raceHandler);
  const staleDelete = desktop.waitForResponse(r => r.url().endsWith('/pending-inputs/' + itemAId) && r.request().method() === 'DELETE');
  await desktop.locator('.pq-item', { hasText: '条目 A-手机第2版' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await desktop.locator('.pq-item', { hasText: '条目 A-手机第3版' }).waitFor();
  assert.equal((await staleDelete).status(), 412);
  await desktop.unroute(`**/pending-inputs/${itemAId}`, raceHandler);
  assert.equal(seenDeleteIfMatch, '"2"');
  assert.equal(seenDeleteStatus, 412);

  // 2. P1：延迟 PATCH 204 不得误关另一条 B 正在进行的编辑与未保存草稿。
  let resolvePatchASent;
  const patchASent = new Promise(r => { resolvePatchASent = r; });
  let releasePatchA;
  const waitReleasePatchA = new Promise(r => { releasePatchA = r; });
  let resolvePatchADone;
  const patchADone = new Promise(r => { resolvePatchADone = r; });
  const delayPatchA = async route => {
    if (route.request().method() !== 'PATCH') return route.continue();
    const resp = await route.fetch();
    assert.equal(resp.status(), 204);
    resolvePatchASent();
    await waitReleasePatchA;
    await route.fulfill({ response: resp });
    resolvePatchADone();
  };
  await desktop.route(`**/pending-inputs/${itemAId}`, delayPatchA);

  await desktop.locator('.pq-item', { hasText: '条目 A-手机第3版' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').fill('条目 A-延迟保存');
  await desktop.getByRole('button', { name: '保存修改' }).click();
  await patchASent;

  // 在 A 的 204 响应仍被延迟期间，打开 B 编辑并输入草稿。
  await desktop.locator('.pq-item', { hasText: '条目 B' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').fill('条目 B-未保存草稿');
  assert.equal(await desktop.locator('.pq-edit-input').inputValue(), '条目 B-未保存草稿');

  // 放行 A 的延迟 204，等待客户端处理完响应与 finally。
  const patchARespWait = desktop.waitForResponse(
    res => res.url().includes(`/pending-inputs/${itemAId}`) && res.request().method() === 'PATCH',
  );
  releasePatchA();
  await Promise.all([patchADone, patchARespWait]);
  await desktop.waitForFunction(() => {
    const rowA = Array.from(document.querySelectorAll('.pq-item')).find(n => n.textContent.includes('条目 A-延迟保存'));
    const editBtn = rowA?.querySelector('[data-pq-action="edit"]');
    return Boolean(editBtn && !editBtn.disabled);
  });
  await desktop.unroute(`**/pending-inputs/${itemAId}`, delayPatchA);

  // B 的编辑框与草稿必须完好保留。
  assert.equal(await desktop.locator('.pq-edit-input').count(), 1);
  assert.equal(await desktop.locator('.pq-edit-input').inputValue(), '条目 B-未保存草稿');
  await desktop.getByRole('button', { name: '取消编辑' }).click();

  // 3. P2：撤回非末条 A，让 WebSocket 先到、HTTP 204 后到，两路完成后焦点仍停在相邻条目 B 的「编辑」并可 Tab 导航。
  let resolveDeleteASent;
  const deleteASent = new Promise(r => { resolveDeleteASent = r; });
  let releaseDeleteA;
  const waitReleaseDeleteA = new Promise(r => { releaseDeleteA = r; });
  const delayDeleteA = async route => {
    if (route.request().method() !== 'DELETE') return route.continue();
    const resp = await route.fetch();
    assert.equal(resp.status(), 204);
    resolveDeleteASent();
    await waitReleaseDeleteA;
    await route.fulfill({ response: resp });
  };
  await desktop.route(`**/pending-inputs/${itemAId}`, delayDeleteA);

  const deleteARespWait = desktop.waitForResponse(
    res => res.url().includes(`/pending-inputs/${itemAId}`) && res.request().method() === 'DELETE',
  );
  await desktop.locator('.pq-item', { hasText: '条目 A-延迟保存' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await desktop.locator('.pq-item', { hasText: '条目 A-延迟保存' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await deleteASent;

  // 先确认 WS 已删除 A 并把焦点移到相邻条目 B 的「编辑」。
  await desktop.waitForFunction(() => {
    const items = document.querySelectorAll('.pq-item');
    return items.length === 2
      && document.activeElement?.getAttribute('aria-label') === '编辑此待处理消息'
      && document.activeElement?.closest('.pq-item')?.textContent?.includes('条目 B');
  });

  // 放行延迟的 HTTP 204，等待 HTTP 收尾与渲染完成后再次断言焦点。
  releaseDeleteA();
  await deleteARespWait;
  await desktop.evaluate(() => new Promise(r => requestAnimationFrame(() => setTimeout(r, 60))));
  await desktop.unroute(`**/pending-inputs/${itemAId}`, delayDeleteA);

  const focusAfterBoth = await desktop.evaluate(() => ({
    tag: document.activeElement?.tagName,
    label: document.activeElement?.getAttribute('aria-label'),
    rowText: document.activeElement?.closest('.pq-item')?.textContent || '',
  }));
  assert.equal(focusAfterBoth.tag, 'BUTTON');
  assert.equal(focusAfterBoth.label, '编辑此待处理消息');
  assert.match(focusAfterBoth.rowText, /条目 B/);

  // 再按一次 Tab，确认可连续向 B 的下一个按钮「撤回」导航。
  await desktop.keyboard.press(nextControlKey);
  const focusAfterTab = await desktop.evaluate(() => ({
    tag: document.activeElement?.tagName,
    label: document.activeElement?.getAttribute('aria-label'),
    rowText: document.activeElement?.closest('.pq-item')?.textContent || '',
  }));
  assert.equal(focusAfterTab.tag, 'BUTTON');
  assert.equal(focusAfterTab.label, '撤回此待处理消息');
  assert.match(focusAfterTab.rowText, /条目 B/);

  // 4. P2：保持 WebSocket 在线但中断 PATCH，触发快照重同步；同时验证「请求未送达」与「已写入但响应丢失」两类场景。
  await desktop.evaluate(() => {
    window.__syncLog = [];
    window.addEventListener('aura:session-state', () => {
      window.__syncLog.push(Boolean(window.auraGetSessionContext?.().queueSynced));
    });
  });

  // 4A：请求未送达服务端 -> 触发重同步（queueSynced 经历 false -> true），保留草稿并开放重新保存。
  await desktop.locator('.pq-item', { hasText: '条目 B' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await desktop.locator('.pq-edit-input').fill('条目 B-断网未送达');
  const abortBeforeServer = route => {
    if (route.request().method() !== 'PATCH') return route.continue();
    return route.abort('failed');
  };
  await desktop.route('**/pending-inputs/*', abortBeforeServer);
  await desktop.getByRole('button', { name: '保存修改' }).click();
  await desktop.locator('.pq-error').getByText(/已重新核对服务端状态：修改尚未保存/).waitFor();
  await desktop.unroute('**/pending-inputs/*', abortBeforeServer);

  const syncLogA = await desktop.evaluate(() => window.__syncLog.slice());
  const falseIdxA = syncLogA.indexOf(false);
  assert.ok(falseIdxA >= 0 && syncLogA.indexOf(true, falseIdxA) > falseIdxA, `expected queueSynced false -> true, got ${JSON.stringify(syncLogA)}`);
  assert.equal(await desktop.locator('.pq-edit-input').inputValue(), '条目 B-断网未送达');
  assert.equal(await desktop.getByRole('button', { name: '保存修改' }).isDisabled(), false);

  // 4B：服务端实际已写入但 HTTP 响应丢失 -> 重同步拉取最新快照，自动确认修改已生效并关闭编辑区。
  await desktop.evaluate(() => { window.__syncLog = []; });
  await desktop.locator('.pq-edit-input').fill('条目 B-写入但丢响应');
  const dropAfterWrite = async route => {
    if (route.request().method() !== 'PATCH') return route.continue();
    const resp = await route.fetch();
    assert.equal(resp.status(), 204);
    await route.abort('failed');
  };
  await desktop.route('**/pending-inputs/*', dropAfterWrite);
  await desktop.getByRole('button', { name: '保存修改' }).click();
  await desktop.locator('.pq-sync-note').getByText(/已重新核对最新快照：修改已生效/).waitFor();
  await desktop.unroute('**/pending-inputs/*', dropAfterWrite);

  const syncLogB = await desktop.evaluate(() => window.__syncLog.slice());
  const falseIdxB = syncLogB.indexOf(false);
  assert.ok(falseIdxB >= 0 && syncLogB.indexOf(true, falseIdxB) > falseIdxB, `expected queueSynced false -> true, got ${JSON.stringify(syncLogB)}`);
  assert.equal(await desktop.locator('.pq-edit-input').count(), 0);
  await desktop.locator('.pq-item', { hasText: '条目 B-写入但丢响应' }).waitFor();

  assert.deepEqual(errors, []);
});

test('队列草稿恢复、冲突确认和快照反馈', async t => {
  const model = await startControlledOpenAI(t);
  const { url, browser } = await launchQueueHost(t, model.url);
  const conv = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '队列恢复' }),
  })).json();
  const messages = url + '/api/v1/conversations/' + conv.id + '/messages';
  const entered = model.hold(1);
  for (const text of ['阻塞轮', '任务 A', '任务 B', '任务 C', '置顶任务', '补充任务']) {
    const response = await fetch(messages, {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ text, mode: 'normal' }),
    });
    assert.equal(response.status, 202);
    if (text === '阻塞轮') await entered;
  }
  const openPanel = async sub => {
    const page = await browser.newPage({ serviceWorkers: 'block' });
    sub.after(() => page.close());
    page.setDefaultTimeout(4000);
    await page.goto(url);
    await page.locator('#pendingQueueToggle').click();
    return page;
  };
  const row = (page, text) => page.locator('.pq-item', { hasText: text });
  const button = (parent, name) => parent.getByRole('button', { name, exact: true });
  const editor = page => page.getByRole('textbox', { name: '编辑待处理消息' });

  try {
    await t.test('保存 A 失败后可恢复 A 并继续编辑 B', async sub => {
      const page = await openPanel(sub);
      let intercept;
      const intercepted = new Promise(resolve => { intercept = resolve; });
      await page.route('**/pending-inputs/*', route => intercept(route), { times: 1 });
      await button(row(page, '任务 A'), '编辑此待处理消息').click();
      await editor(page).fill('任务 A 的新内容');
      await button(page, '保存修改').click();
      const request = await intercepted;
      await button(row(page, '任务 B'), '编辑此待处理消息').click();
      await editor(page).fill('任务 B 的未保存内容');
      const reconnected = page.waitForEvent('websocket');
      await request.abort('failed');
      await reconnected;
      await button(row(page, '任务 A'), '恢复未保存的修改').click();
      assert.equal(await editor(page).inputValue(), '任务 A 的新内容');
      await button(page, '保存修改').click();
      await row(page, '任务 A 的新内容').locator('.pq-text').waitFor();
      await button(row(page, '任务 B'), '恢复未保存的修改').click();
      assert.equal(await editor(page).inputValue(), '任务 B 的未保存内容');
    });

    await t.test('文本冲突须在按钮上确认覆盖', async sub => {
      const page = await openPanel(sub);
      const peer = await openPanel(sub);
      for (const p of [page, peer]) await button(row(p, '任务 B'), '编辑此待处理消息').click();
      await editor(page).fill('本地 B');
      await editor(peer).fill('远端 B');
      await button(peer, '保存修改').click();
      await page.locator('.pq-conflict').getByText('远端 B').waitFor();
      await editor(page).press('Enter');
      await page.keyboard.press(nextControlKey);
      await page.keyboard.press(nextControlKey);
      assert.equal(await page.evaluate(() => document.activeElement.textContent), '基于新版重新保存');
      assert.equal(await row(peer, '远端 B').locator('.pq-text').textContent(), '远端 B');
      await page.keyboard.press('Enter');
      await row(peer, '本地 B').locator('.pq-text').waitFor();
    });

    await t.test('A 已写入但丢响应时保留 B，已生效的 A 无需恢复', async sub => {
      const page = await openPanel(sub);
      let intercept;
      const intercepted = new Promise(resolve => { intercept = resolve; });
      await page.route('**/pending-inputs/*', route => intercept(route), { times: 1 });
      await button(row(page, '任务 A'), '编辑此待处理消息').click();
      await editor(page).fill('已写入的 A');
      await button(page, '保存修改').click();
      const request = await intercepted;
      await button(row(page, '任务 C'), '编辑此待处理消息').click();
      await editor(page).fill('保留这段草稿');
      assert.equal((await request.fetch()).status(), 204);
      await request.abort('failed');
      await page.getByText(/已重新核对最新快照：修改已生效/).waitFor();
      assert.equal(await editor(page).inputValue(), '保留这段草稿');
      await button(row(page, '已写入的 A'), '编辑此待处理消息').waitFor();
      assert.equal(await button(page, '恢复未保存的修改').count(), 0);
    });

    await t.test('输入法 Esc 与 229 保留正文，普通 Esc 退出', async sub => {
      const page = await openPanel(sub);
      await button(row(page, '任务 C'), '编辑此待处理消息').click();
      await editor(page).fill('中文草稿');
      for (const composing of [true, false]) {
        await editor(page).evaluate((field, composing) => {
          const event = new KeyboardEvent('keydown', {
            key: 'Escape', bubbles: true, cancelable: true, isComposing: composing,
          });
          if (!composing) Object.defineProperty(event, 'keyCode', { value: 229 });
          field.dispatchEvent(event);
        }, composing);
        assert.equal(await editor(page).inputValue(), '中文草稿');
      }
      await editor(page).press('Escape');
      assert.equal(await editor(page).count(), 0);
      assert.equal(await page.evaluate(() => document.activeElement.getAttribute('aria-label')), '编辑此待处理消息');
    });

    for (const [path, text, label, group, position] of [
      ['move-to-front', '置顶任务', '将此消息移到队首', '接下来执行', '普通队首'],
      ['steer', '补充任务', '将此消息加入当前轮', '补充本轮', '本轮补充'],
    ]) {
      await t.test(path + ' 丢失响应后显示快照中的实际位置', async sub => {
        const page = await openPanel(sub);
        await page.route('**/' + path, route => route.abort('failed'), { times: 1 });
        await button(row(page, text), label).click();
        await page.getByText(/仍在普通队列中/).waitFor();
        await page.route('**/' + path, async route => {
          assert.equal((await route.fetch()).status(), 204);
          await route.abort('failed');
        });
        await button(row(page, text), label).click();
        await page.locator('.pq-sync-note').getByText(new RegExp(position)).waitFor();
        assert.equal(await page.locator('.pq-group', { hasText: group }).locator('.pq-text').first().textContent(), text);
        assert.equal(await page.getByText(/正在重新核对/).count(), 0);
      });
    }

    await t.test('长队列同步后继续在可见的原位置编辑', async sub => {
      const page = await openPanel(sub);
      for (let n = 1; n <= 12; n++) {
        const response = await fetch(messages, {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ text: '排队任务 ' + n, mode: 'normal' }),
        });
        assert.equal(response.status, 202);
      }
      await button(row(page, '排队任务 12'), '编辑此待处理消息').click();
      await editor(page).fill('保留输入位置');
      await editor(page).press('ArrowLeft');
      await fetch(messages, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ text: '另一端刚加入', mode: 'normal' }),
      });
      await row(page, '另一端刚加入').waitFor({state: 'attached'});
      assert.equal(await editor(page).evaluate(field => {
        const box = field.getBoundingClientRect();
        const hit = document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
        return document.activeElement === field && hit === field;
      }), true);
      await page.keyboard.insertText('新');
      assert.equal(await editor(page).inputValue(), '保留输入位新置');
    });
  } finally {
    model.releaseAll();
  }
});

test('轮次日志写入失败后队首仍可编辑，存储恢复后按序继续', { timeout: 30000 }, async t => {
  const model = await startControlledOpenAI(t);
  const { url, dir, browser } = await launchQueueHost(t, model.url);
  const base = url + '/api/v1/conversations';
  const post = (path, data) => fetch(path, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data),
  });
  const conv = await (await post(base, { title: '恢复队列' })).json();
  const log = path.join(dir, '.aura', 'conversations', conv.id, conv.root_session_id + '_turns.jsonl');
  const messages = base + '/' + conv.id + '/messages';
  const entered = model.hold(1);
  assert.equal((await post(messages, { text: '正在执行' })).status, 202);
  await entered;
  assert.equal((await post(messages, { text: '原队首', mode: 'normal' })).status, 202);
  const page = await browser.newPage({ serviceWorkers: 'block' });
  page.setDefaultTimeout(5000);
  await page.goto(url);
  await page.locator('#pendingQueueToggle').click();
  await rename(log, log + '.saved');
  await mkdir(log);
  model.release(1);
  await page.getByText('队列暂停', { exact: true }).waitFor();
  await page.getByText(/队首消息未能启动/).waitFor();
  assert.equal(model.getRequests().length, 1);
  await page.reload();
  await page.getByText('队列暂停', { exact: true }).click();
  await page.getByRole('button', { name: '编辑此待处理消息' }).click();
  const editor = page.getByRole('textbox', { name: '编辑待处理消息' });
  await editor.fill('保留的队首');
  await editor.press('Enter');
  await editor.waitFor({state:'hidden'});
  await page.locator('#pendingQueueBody .pq-item .pq-text').filter({ hasText: /^保留的队首$/ }).waitFor();
  await rm(log, { recursive: true });
  await rename(log + '.saved', log);
  await page.getByRole('textbox', { name: '消息', exact: true }).fill('恢复后发送');
  await page.getByRole('button', { name: '发送消息', exact: true }).click();
  await page.locator('#timeline').getByText('reply-#3', { exact: true }).waitFor();
  assert.deepEqual(model.getRequests().slice(1).map(r => r.messages.at(-1).content), ['保留的队首', '恢复后发送']);
  assert.equal(await page.locator('#pendingQueue').isVisible(), false);
});

test('日常续聊：草稿、恢复连接和阅读位置', async t => {
  const model = await startControlledOpenAI(t);
  const { url, browser } = await launchQueueHost(t, model.url);
  const base = url + '/api/v1/conversations';
  const post = (path, data) => fetch(path, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data),
  });
  const a = await (await post(base, { title: '旧会话' })).json();
  const b = await (await post(base, { title: '新会话' })).json();
  const messages = base + '/' + a.id + '/messages';
  async function open(sub, width = 1280) {
    const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width, height: 800 }, hasTouch: width < 500 });
    const errors = [];
    page.on('pageerror', err => errors.push(err.message));
    sub.after(async () => { await page.close(); assert.deepEqual(errors, []); });
    page.setDefaultTimeout(4500);
    return page;
  }
  async function select(page, conv) {
    if (!await page.locator('#history').isVisible()) await page.locator('#sidebar').click();
    await page.locator('#history .hist').filter({ hasText: conv.title }).click();
    await page.waitForFunction(title => document.querySelector('#crumb').textContent === title, conv.title);
    await page.waitForFunction(() => window.auraGetSessionContext().queueSynced);
  }

  await t.test('移动端刷新回到原会话，附件丢失可见且草稿隔离', async sub => {
    const page = await open(sub, 390);
    await page.goto(url);
    const input = page.locator('#promptInput');
    await select(page, b);
    await input.fill('独立草稿');
    await select(page, a);
    await input.fill('第一行\n第二行');
    await page.locator('#attachmentPicker').setInputFiles({name:'一.txt',mimeType:'text/plain',buffer:Buffer.from('test')});
    await page.reload();
    await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);
    assert.equal(await page.locator('#crumb').textContent(), a.title);
    assert.equal(await input.inputValue(), '第一行\n第二行');
    await page.getByText(/请重新添加.*附件/).waitFor();
    assert.equal(await page.locator('#sendBtn').isDisabled(), true);
    await page.getByRole('button', {name:'仅保留文字'}).click();
    await select(page, b);
    assert.equal(await input.inputValue(), '独立草稿');
    await select(page, a);
    await page.locator('#sendBtn').tap();
    await page.locator('#timeline').getByText('reply-#1', {exact:true}).waitFor();
    await page.reload();
    await page.locator('#timeline').getByText('reply-#1', {exact:true}).waitFor();
    assert.equal(await input.inputValue(), '');
  });

  await t.test('迟到的发送回执只清理原会话的已发草稿', async sub => {
    const page = await open(sub);
    await page.goto(url);
    await select(page, a);
    const input = page.locator('#promptInput');
    const received = Promise.withResolvers(), release = Promise.withResolvers();
    await page.route(messages, async route => {
      const response = await route.fetch();
      received.resolve();
      await release.promise;
      await route.fulfill({ response });
    });
    const accepted = page.waitForResponse(r => r.url() === messages && r.status() === 202);
    try {
      await input.fill('已发出');
      await input.press('Enter');
      await received.promise;
      await select(page, b);
      await input.fill('未发出');
      assert.equal(await page.locator('#sendBtn').isEnabled(), true, '另一会话仍可发送');
    } finally { release.resolve(); }
    await accepted;
    assert.equal(await input.inputValue(), '未发出');
    await select(page, a);
    assert.equal(await input.inputValue(), '');
  });

  await t.test('消息已接收但响应丢失，不自动重发，迟到的核对结果不清除新草稿', async sub => {
    const page = await open(sub);
    await page.goto(url);
    await select(page, a);
    const next = model.getRequests().length + 1;
    await page.route(messages, async route => {
      assert.equal((await route.fetch()).status(), 202);
      await route.abort('failed');
    }, {times: 1});
    const input = page.locator('#promptInput');
    await input.fill('核对接收结果');
    await input.press('Enter');
    const notice = page.getByText(/发送结果未知/);
    await notice.waitFor();
    await page.locator('#timeline').getByText('reply-#' + next, {exact:true}).waitFor();
    await select(page, b);
    assert.equal(await notice.isVisible(), false);
    await select(page, a);
    await notice.waitFor();
    await page.reload();
    await notice.waitFor();
    assert.equal(await input.inputValue(), '核对接收结果');
    assert.equal(model.getRequests().length, next);
    const release = Promise.withResolvers();
    const receipt = messages + '/receipt**';
    await page.route(receipt, async route => {
      const response = await route.fetch();
      await release.promise;
      await route.fulfill({response});
    }, {times:1});
    const received = page.waitForResponse(receipt);
    try {
      await page.getByRole('button', {name:'核对发送结果'}).click();
      await page.getByText(/正在核对发送结果/).waitFor();
      assert.equal(await page.locator('#sendBtn').isDisabled(), true);
      await input.fill('下一条消息');
    } finally { release.resolve(); }
    assert.equal((await received).status(), 200);
    await select(page, b);
    await select(page, a);
    assert.equal(await input.inputValue(), '下一条消息');
    assert.equal(await notice.isVisible(), false);
    await input.press('Enter');
    await page.locator('#timeline').getByText('reply-#' + (next + 1), {exact:true}).waitFor();
  });

  await t.test('手机刷新后核对已受理的附件，无需重传也不会重复发送', async sub => {
    const page = await open(sub, 390);
    await page.goto(url);
    await select(page, a);
    const next = model.getRequests().length + 1;
    let sent = 0;
    await page.route(messages, async route => {
      sent++;
      assert.equal((await route.fetch()).status(), 202);
      await route.abort('failed');
    });
    const input = page.locator('#promptInput');
    await input.fill('核对已上传附件');
    await page.locator('#attachmentPicker').setInputFiles({name:'one.txt', mimeType:'text/plain', buffer:Buffer.from('one')});
    await page.locator('#sendBtn').tap();
    await page.getByText(/发送结果未知/).waitFor();
    await page.reload();
    await page.getByText(/发送结果未知/).waitFor();
    const check = page.getByRole('button', {name:'核对发送结果'});
    await page.route(messages + '/receipt**', route => route.abort('failed'), { times:1 });
    await check.tap();
    await page.getByText(/暂时无法核对/).waitFor();
    assert.equal(await input.inputValue(), '核对已上传附件');
    await check.tap();
    await page.getByText(/已确认受理/).waitFor();
    assert.equal(await input.inputValue(), '');
    assert.equal(await page.locator('#missingFiles').isVisible(), false);
    await page.locator('#timeline').getByText('reply-#' + next, {exact:true}).waitFor();
    assert.equal(sent, 1);
    assert.equal(model.getRequests().length, next);
    await input.fill('下一次输入');
    assert.equal(await page.getByText(/已确认受理/).isVisible(), false);
  });

  await t.test('未送达时保留草稿和请求标识，网关丢回执后重试也只执行一次', async sub => {
    const page = await open(sub);
    await page.goto(url);
    await select(page, a);
    const next = model.getRequests().length + 1;
    const ids = [];
    await page.route(messages, async route => {
      ids.push(route.request().postDataJSON().client_request_id);
      if (ids.length === 1) return route.abort('failed');
      if (ids.length === 2) {
        assert.equal((await route.fetch()).status(), 202);
        return route.fulfill({ status:504, body:'gateway timeout' });
      }
      return route.continue();
    });
    const input = page.locator('#promptInput');
    await input.fill('核对后重试');
    await input.press('Enter');
    await page.getByRole('button', {name:'核对发送结果'}).click();
    await page.getByText(/暂未查到受理记录/).waitFor();
    assert.equal(await input.inputValue(), '核对后重试');
    assert.equal(ids.length, 1);
    await page.locator('#sendBtn').click();
    await page.getByText(/发送结果未知/).waitFor();
    await page.locator('#sendBtn').click();
    await page.waitForFunction(() => document.querySelector('#promptInput').value === '');
    await page.locator('#timeline').getByText('reply-#' + next, {exact:true}).waitFor();
    assert.ok(ids[0]);
    assert.deepEqual(ids, [ids[0], ids[0], ids[0]]);
    assert.equal(model.getRequests().length, next);
  });

  await t.test('首次加载失败可直接重试且不误建会话', async sub => {
    const page = await open(sub, 390);
    await page.route(base, route => route.fulfill({status:503, body:'unavailable'}), { times:1 });
    await page.goto(url);
    await page.getByRole('button', { name:'重新连接', exact:true }).waitFor();
    assert.equal(await page.locator('#sendBtn').isDisabled(), true);
    await page.getByRole('button', { name:'重新连接', exact:true }).click();
    await page.waitForFunction(() => window.auraGetSessionContext().queueSynced);
    assert.equal(await page.locator('#sendBtn').isEnabled(), true);
    assert.equal((await (await fetch(base)).json()).conversations.length, 2);
  });

  await t.test('上滑读历史时新回复不抢位置，可以回到最新消息', async sub => {
    const page = await open(sub);
    await page.goto(url);
    await select(page, a);
    const next = model.getRequests().length + 1;
    const entered = model.hold(next);
    try {
      await post(messages, { text: '很长的问题\n'.repeat(100) });
      await entered;
      const chat = page.locator('#conversation');
      await page.waitForFunction(() => document.querySelector('#conversation').scrollTop > 800);
      await chat.hover();
      await page.mouse.wheel(0, -5000);
      await page.waitForFunction(() => document.querySelector('#conversation').scrollTop < 10);
      model.release(next);
      await page.locator('#timeline').getByText('reply-#' + next, {exact:true}).waitFor({state:'attached'});
      await page.waitForFunction(() => window.auraGetSessionContext().status === 'idle');
      assert.ok(await chat.evaluate(el => el.scrollTop < 10));
      await page.getByRole('button', {name:'回到最新消息'}).click();
      assert.ok(await chat.evaluate(el => el.scrollHeight - el.clientHeight - el.scrollTop < 5));
    } finally { model.release(next); }
  });
});

test('Aura 图标在文件预览和运行服务下都能加载', async t => {
  const { url, dir, browser } = await launchQueueHost(t);
  const preview = new URL('../../internal/server/web/index.html', import.meta.url).href;
  for (const address of [preview, url]) {
    await t.test(new URL(address).protocol, async sub => {
      const page = await browser.newPage({ viewport: {width: 1440, height: 900}, colorScheme: 'dark' });
      sub.after(() => page.close());
      page.setDefaultTimeout(4000);
      await page.goto(address);
      const icons = page.locator('.brand img, #homeGalaxyMount .galaxy-core img');
      await icons.nth(1).waitFor({ state: 'attached' });
      const broken = await icons.evaluateAll(async images => {
        await Promise.allSettled(images.map(image => image.decode()));
        return images.filter(image => !image.naturalWidth || !image.naturalHeight).map(image => image.src);
      });
      assert.deepEqual(broken, []);
      if (address === preview) return;
      const token = (await readFile(path.join(dir, '.aura', 'token'), 'utf8')).trim();
      await page.locator('#tokenInput').fill(token);
      await page.locator('#saveTokenBtn').click();
      const planets = page.locator('#homeGalaxyMount .galaxy-planet');
      await planets.first().waitFor();
      assert.equal(await planets.count(), 12);
      await page.locator('#homeGalaxyCta').click();
      const options = page.locator('#hubOrbitStrip').getByRole('button');
      assert.equal(await options.count(), 14);
      await page.locator('#hubOrbitStrip').getByRole('button', {name:'Anthropic'}).click();
      await page.locator('#hubInspector').getByRole('heading', {name:/Anthropic/}).waitFor();
    });
  }
});

test('首次使用：默认鉴权、演示模型、首条消息与刷新续聊', async t => {
  const { url, dir, browser } = await launchQueueHost(t);
  const token = (await readFile(path.join(dir, '.aura', 'token'), 'utf8')).trim();
  assert.equal((await fetch(url + '/api/v1/conversations')).status, 401);
  const page = await browser.newPage({ viewport: {width: 390, height: 830}, isMobile: true, hasTouch: true });
  page.setDefaultTimeout(6000);
  await page.goto(url + '/#token=' + token);
  const input = page.locator('#promptInput');
  await input.fill('第一条消息');
  assert.equal(new URL(page.url()).hash, '');
  await page.locator('#sendBtn').tap();
  const reply = page.locator('#timeline').getByText(/Aura Demo 模式已收到/);
  await reply.waitFor();
  await page.reload();
  await reply.waitFor();
  assert.equal(await input.inputValue(), '');
  await input.fill('继续');
  await page.locator('#sendBtn').tap();
  await reply.nth(1).waitFor();
  assert.equal(await page.locator('#history .hist').count(), 1);
});

test('P1：消息幂等重试（含附件防重）与服务重启后队列恢复', { timeout: 30000 }, async t => {
  const model = await startControlledOpenAI(t);
  t.after(() => model.releaseAll());
  const { url, dir, browser, restart } = await launchQueueHost(t, model.url);
  const base = url + '/api/v1/conversations';
  const post = (p, data) => fetch(p, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data),
  });
  const conv = await (await post(base, { title: 'P1可靠性' })).json();
  const messages = base + '/' + conv.id + '/messages';

  const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  page.setDefaultTimeout(6000);
  await page.goto(url);
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === 'P1可靠性');
  await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);

  // 1. 丢回执后刷新并重试同一草稿：复用 client_request_id，服务端去重，不重复启动第二轮。
  const seenReqIDs = [];
  await page.route(messages, async route => {
    const body = route.request().postDataJSON();
    seenReqIDs.push(body.client_request_id);
    const resp = await route.fetch();
    assert.equal(resp.status(), 202);
    await route.abort('failed');
  }, { times: 1 });

  const input = page.locator('#promptInput');
  await input.fill('幂等首轮');
  await input.press('Enter');
  await page.getByText(/发送结果未知/).waitFor();
  await page.locator('#timeline').getByText('reply-#1', { exact: true }).waitFor();

  await page.reload();
  await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);
  assert.equal(await input.inputValue(), '幂等首轮');

  let retryRespBody = null;
  await page.route(messages, async route => {
    const body = route.request().postDataJSON();
    seenReqIDs.push(body.client_request_id);
    const resp = await route.fetch();
    retryRespBody = await resp.json();
    await route.fulfill({ response: resp });
  }, { times: 1 });
  await page.locator('#sendBtn').click();
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');
  assert.equal(seenReqIDs.length, 2);
  assert.ok(seenReqIDs[0], 'must generate non-empty client_request_id');
  assert.equal(seenReqIDs[0], seenReqIDs[1], 'retry after reload must reuse client_request_id');
  assert.equal(retryRespBody?.duplicate, true);
  assert.equal(model.getRequests().length, 1);

  // 2. 运行中带附件提交丢回执后重试：队列只有 1 条且磁盘附件仅 1 份。
  const turn2Entered = model.hold(2);
  await input.fill('阻塞第二轮');
  await input.press('Enter');
  await turn2Entered;
  await page.waitForFunction(() => !document.querySelector('#attachBtn').disabled && !document.querySelector('#promptInput').value);

  await page.locator('#attachmentPicker').setInputFiles({
    name: 'spec.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('IDEM_FILE_BYTES'),
  });
  await page.locator('#attachmentDraft').getByText('spec.txt', {exact:true}).waitFor();
  await input.fill('带附件幂等');
  await page.route(messages, async route => {
    assert.equal((await route.fetch()).status(), 202);
    await route.abort('failed');
  }, { times: 1 });
  await page.locator('#sendBtn').click();
  await page.getByText(/发送结果未知/).waitFor();
  await page.locator('#pendingQueueToggle').getByText('待处理 1').waitFor();

  // 用户手动再次点击发送：复用同一 client_request_id，不增加第二条队列项，磁盘仍只有 1 份附件。
  await page.locator('#sendBtn').click();
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');
  await page.locator('#pendingQueueToggle').getByText('待处理 1').waitFor();
  const attDir = path.join(dir, '.aura', 'conversations', conv.id, 'attachments');
  assert.equal((await readdir(attDir)).length, 1);

  // 3. 排队更多消息（含附件、编辑、置顶、撤回与未消费本轮补充），重启真实 aura serve 后恢复且不自动执行工具。
  await page.locator('#attachmentPicker').setInputFiles({
    name: 'keep.txt',
    mimeType: 'text/plain',
    buffer: Buffer.from('KEEP_AFTER_RESTART'),
  });
  await input.fill('保留附件 C');
  await page.locator('#sendBtn').click();
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await input.fill('将被撤回 B');
  await input.press('Enter');
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');

  await page.locator('#pendingQueueToggle').click();
  // 撤回 B，置顶 C，编辑 C。
  await page.locator('.pq-item', { hasText: '将被撤回 B' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await page.locator('.pq-item', { hasText: '将被撤回 B' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await page.locator('.pq-item', { hasText: '保留附件 C' }).getByRole('button', { name: '将此消息移到队首' }).click();
  await page.locator('.pq-item', { hasText: '保留附件 C' }).getByRole('button', { name: '编辑此待处理消息' }).click();
  await page.locator('.pq-edit-input').fill('保留附件 C-已改');
  await page.getByRole('button', { name: '保存修改' }).click();
  await page.locator('.pq-item', { hasText: '保留附件 C-已改' }).waitFor();

  // 提交一条未消费的本轮补充 S。
  await page.locator('#mode').selectOption('steer');
  await input.fill('未消费补充 S');
  await input.press('Enter');
  await page.locator('#pendingQueueToggle').getByText('待处理 3').waitFor();

  // 重启真实 aura serve（使用 SIGKILL 模拟进程强退）。
  const reqCountBeforeRestart = model.getRequests().length;
  await restart('SIGKILL');
  model.releaseAll();

  // 重启后只读核对历史回执，不应恢复队列或触发模型请求。
  const receipt = await fetch(messages + '/receipt?client_request_id=' + encodeURIComponent(seenReqIDs[0]));
  assert.deepEqual(await receipt.json(), {accepted:true});
  await delay(200);
  assert.equal(model.getRequests().length, reqCountBeforeRestart);

  await page.reload();
  await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);
  await page.locator('#pendingQueueToggle').getByText('待处理 3').waitFor();
  await page.locator('#pendingQueueToggle').getByText('队列暂停').waitFor();
  await page.locator('#pendingQueueToggle').click();

  const restoredTexts = await page.locator('.pq-item .pq-text').allTextContents();
  assert.deepEqual(restoredTexts, ['未消费补充 S', '保留附件 C-已改', '带附件幂等']);

  // 重启后撤回「带附件幂等」，验证其附件从磁盘删除（仅剩 keep.txt 的 1 个目录）。
  await page.locator('.pq-item', { hasText: '带附件幂等' }).getByRole('button', { name: '撤回此待处理消息' }).click();
  await page.locator('.pq-item', { hasText: '带附件幂等' }).getByRole('button', { name: '确认撤回此待处理消息' }).click();
  await page.locator('#pendingQueueToggle').getByText('待处理 2').waitFor();
  assert.equal((await readdir(attDir)).length, 1);

  // 点击「继续执行」，依次执行「未消费补充 S」与「保留附件 C-已改」，且 keep.txt 可下载完整字节。
  await page.getByRole('button', { name: '继续执行待处理队列' }).click();
  await page.locator('#timeline').getByText('reply-#4', { exact: true }).waitFor();
  await page.waitForFunction(() => document.querySelector('#pendingQueue').hidden);

  const snap = await (await fetch(base + '/' + conv.id)).json();
  const userMsgs = snap.items.filter(i => i.message?.role === 'user');
  assert.deepEqual(userMsgs.map(i => i.message.text), ['幂等首轮', '阻塞第二轮', '未消费补充 S', '保留附件 C-已改']);
  const keepAtt = userMsgs.at(-1).message.attachments?.[0];
  assert.ok(keepAtt?.id, 'restored message must retain attachment');
  const keepBody = await (await fetch(`${base}/${conv.id}/attachments/${keepAtt.id}`)).text();
  assert.equal(keepBody, 'KEEP_AFTER_RESTART');
  assert.deepEqual(errors, []);
});

test('P1：长会话首帧分页、按需加载更早轮次、压缩与分支及重连滚动保持', { timeout: 30000 }, async t => {
  const model = await startControlledOpenAI(t);
  t.after(() => model.releaseAll());
  const { url, dir, browser, restart } = await launchQueueHost(t, model.url);

  // 预置 45 轮长会话（第 15 轮包含上下文压缩摘要），随后重启让服务端恢复该会话。
  const convID = 'conv_paged_long';
  const sessID = 'sess_paged_long';
  const convDir = path.join(dir, '.aura', 'conversations', convID);
  await mkdir(convDir, { recursive: true });
  const baseTime = Date.now() - 45 * 60000;
  await writeFile(path.join(convDir, 'metadata.jsonl'), JSON.stringify({
    ordinal: 1,
    payload: { id: convID, title: '长会话分页', root_session_id: sessID, harness_id: 'builtin', created_at: baseTime, updated_at: baseTime + 45 * 60000 },
  }) + '\n');
  const itemLines = [];
  const turnLines = [];
  let itemOrd = 1;
  let turnOrd = 1;
  for (let i = 1; i <= 45; i++) {
    const turnID = `turn_${String(i).padStart(2, '0')}`;
    const t0 = baseTime + i * 60000;
    turnLines.push(JSON.stringify({
      ordinal: turnOrd++,
      payload: { compaction: i === 15, turn_id: turnID, status: 'completed', started_at: t0, updated_at: t0 + 1000 },
    }));
    if (i === 15) {
      itemLines.push(JSON.stringify({
        ordinal: itemOrd++,
        payload: { id: 'item_15_sum', turn_id: turnID, kind: 'context_summary', created_at: t0 + 500, context_summary: { through_item_id: 'item_14_a', text: '第 15 轮压缩摘要内容' } },
      }));
    } else {
      itemLines.push(JSON.stringify({
        ordinal: itemOrd++,
        payload: { id: `item_${i}_u`, turn_id: turnID, kind: 'message', created_at: t0, message: { role: 'user', text: `第 ${i} 轮提问` } },
      }));
      itemLines.push(JSON.stringify({
        ordinal: itemOrd++,
        payload: { id: `item_${i}_a`, turn_id: turnID, kind: 'message', created_at: t0 + 800, message: { role: 'assistant', text: `第 ${i} 轮详细回复\n` + '补充分析内容。'.repeat(20) } },
      }));
    }
  }
  await writeFile(path.join(convDir, `${sessID}.jsonl`), itemLines.join('\n') + '\n');
  await writeFile(path.join(convDir, `${sessID}_turns.jsonl`), turnLines.join('\n') + '\n');
  await restart();

  const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  page.setDefaultTimeout(6000);

  await page.goto(url);
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '长会话分页');
  await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);

  // 1. 首帧仅渲染最近 20 轮（turn_26..turn_45），展示加载更早对话入口。
  assert.equal(await page.locator('#timeline .chat-turn').count(), 20);
  await page.locator('#loadOlderHistoryBtn').getByText('已显示 20 / 45 轮').waitFor();
  assert.equal(await page.locator('#chat-turn-turn_15').count(), 0);
  await page.locator('#chat-turn-turn_45').waitFor();

  // 2. 滚到顶部点击「加载更早对话」：加载 turn_06..turn_25（含第 15 轮压缩摘要），保持阅读位置不跳回底部。
  await page.evaluate(() => { document.querySelector('#conversation').scrollTop = 0; });
  await page.locator('#loadOlderHistoryBtn').click();
  await page.locator('#loadOlderHistoryBtn').getByText('已显示 40 / 45 轮').waitFor();
  assert.equal(await page.locator('#timeline .chat-turn').count(), 40);
  await page.locator('#chat-turn-turn_15').getByText('第 15 轮压缩摘要内容').waitFor({ state: 'attached' });
  const scrollStateAfterLoad = await page.evaluate(() => {
    const c = document.querySelector('#conversation');
    return { top: c.scrollTop, bottomDist: c.scrollHeight - c.clientHeight - c.scrollTop, jumpHidden: document.querySelector('#jumpLatest').hidden };
  });
  assert.ok(scrollStateAfterLoad.top > 500, 'scrollTop must shift down by prepended height');
  assert.ok(scrollStateAfterLoad.bottomDist > 100, 'must not jump to bottom when loading older turns');
  assert.equal(scrollStateAfterLoad.jumpHidden, false);

  // 3. 在已展开 40 轮且停留在中部阅读时重连 WebSocket：保持 40 轮窗口与当前阅读位置。
  const savedTop = scrollStateAfterLoad.top;
  await page.evaluate(() => window.auraResyncSession('conv_paged_long'));
  await page.waitForFunction(() => window.auraGetSessionContext()?.queueSynced);
  assert.equal(await page.locator('#timeline .chat-turn').count(), 40);
  const topAfterResync = await page.evaluate(() => document.querySelector('#conversation').scrollTop);
  assert.ok(Math.abs(topAfterResync - savedTop) < 40, `expected scrollTop near ${savedTop}, got ${topAfterResync}`);

  // 4. 在分页加载出的旧轮次（第 14 轮）上发起「从此处分支」，验证新分支成功打开且截止到第 14 轮。
  await page.locator('#chat-turn-turn_14').getByRole('button', { name: '从此处分支' }).click();
  await page.waitForFunction(() => window.auraGetSessionContext()?.convId !== 'conv_paged_long' && window.auraGetSessionContext()?.queueSynced);
  await page.locator('#timeline').getByText('第 14 轮提问').waitFor();
  assert.equal(await page.locator('#timeline').getByText('第 16 轮提问').count(), 0);

  // 5. 切回原长会话，连续加载直至全部 45 轮加载完成，入口消失，点击「回到最新消息」回到底部。
  await page.locator('#history').getByRole('button', { name: '长会话分页', exact: true }).click();
  await page.waitForFunction(() => window.auraGetSessionContext()?.convId === 'conv_paged_long' && window.auraGetSessionContext()?.queueSynced);
  assert.equal(await page.locator('#timeline .chat-turn').count(), 20);
  await page.locator('#loadOlderHistoryBtn').click();
  await page.locator('#loadOlderHistoryBtn').getByText('已显示 40 / 45 轮').waitFor();
  await page.locator('#loadOlderHistoryBtn').click();
  await page.waitForFunction(() => document.querySelectorAll('#timeline .chat-turn').length === 45);
  assert.equal(await page.locator('#historyLoader').count(), 0);
  await page.locator('#chat-turn-turn_01').getByText('第 1 轮提问').waitFor({ state: 'attached' });
  await page.getByRole('button', { name: '回到最新消息' }).click();
  assert.ok(await page.evaluate(() => {
    const c = document.querySelector('#conversation');
    return c.scrollHeight - c.clientHeight - c.scrollTop < 10;
  }));
  assert.deepEqual(errors, []);
});

test('移动抽屉：隔离星系，切换详情、手势关闭和返回焦点', async t => {
  const model = await startControlledOpenAI(t);
  const { url, browser } = await launchQueueHost(t, model.url);
  const page = await browser.newPage({ viewport: {width:430, height:798}, hasTouch:true, isMobile:true, colorScheme:'dark' });
  page.setDefaultTimeout(4500);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(url);
  const core = page.locator('#home .galaxy-core');
  await page.locator('#home .galaxy-planet').first().waitFor();
  const box = await core.boundingBox();
  const runs = page.locator('#tabRuns');
  const panel = page.locator('#diffView');
  const dialog = page.getByRole('dialog', {name:'对话详情'});
  await runs.tap();
  await panel.waitFor();
  await page.touchscreen.tap(box.x + box.width/2, box.y + box.height/2);
  assert.equal(await page.locator('#modelHubDialog').isVisible(), false, '面板内点击不能打开背后的星系');
  await dialog.waitFor();
  const frame = await dialog.boundingBox();
  assert.ok(frame.y > 55 && Math.abs(frame.y + frame.height - 798) < 2);
  await dialog.getByRole('tab', {name:'工作区变更'}).tap();
  await dialog.getByRole('button', {name:'刷新', exact:true}).waitFor();
  await dialog.getByRole('tab', {name:'运行记录'}).tap();
  await dialog.getByText('暂无轮次记录', {exact:true}).waitFor();
  const grip = await dialog.locator('.sheet-grip').boundingBox();
  const drag = async distance => {
    await page.mouse.move(210, grip.y + grip.height/2);
    await page.mouse.down();
    await page.mouse.move(240, grip.y + distance, {steps:5});
    await page.mouse.up();
  };
  await drag(36);
  assert.ok(await dialog.isVisible());
  if (browser.browserType().name() === 'chromium') {
    const client = await page.context().newCDPSession(page);
    const touch = (type, dy) => client.send('Input.dispatchTouchEvent', {
      type, touchPoints: dy == null ? [] : [{x:210, y:grip.y + grip.height/2 + dy}]
    });
    await touch('touchStart', 0);
    await touch('touchMove', 60);
    await touch('touchCancel');
    assert.ok(Math.abs((await dialog.boundingBox()).y - frame.y) < 1);
    await touch('touchStart', 0);
    await touch('touchMove', 140);
    await touch('touchEnd');
    await client.detach();
  } else {
    await drag(150);
  }
  await dialog.waitFor({state:'hidden'});
  await runs.focus();
  await runs.press('Enter');
  await dialog.waitFor();
  await page.mouse.move(210, grip.y + grip.height/2);
  await page.mouse.down();
  await page.mouse.move(180, grip.y + 55, {steps: 3});
  assert.ok((await dialog.boundingBox()).y > frame.y + 20);
  await page.keyboard.press('Escape');
  await page.mouse.up();
  await dialog.waitFor({state:'hidden'});
  assert.ok(await runs.evaluate(b=>b===document.activeElement));
  await page.locator('#tabDiff').tap();
  await dialog.waitFor();
  assert.ok(Math.abs((await dialog.boundingBox()).y - frame.y) < 1);
  await page.touchscreen.tap(205, 40);
  await dialog.waitFor({state:'hidden'});
  await core.tap();
  await page.locator('#hubOrbitStrip .orbit-chip').first().waitFor();
  assert.equal(await page.locator('#hubOrbitStrip .orbit-chip').count(),14);
  await page.locator('#closeModelHub').tap();
  await page.locator('#promptInput').fill('继续编辑');
  assert.equal(await page.locator('#promptInput').inputValue(), '继续编辑');
  assert.deepEqual(errors, []);
});

test('移动抽屉：搜索切换会话模型，保留星系、全部来源及桌面入口', async t => {
  const model = await startControlledOpenAI(t);
  const { url, browser } = await launchQueueHost(t, model.url);
  const api = url + '/api/v1/';
  const provider = {preset_id:'kimi',name:'长名称测试 Kimi',protocol:'openai',base_url:model.url,api_key:'demo',
    default_model:'alpha',models:['alpha','moon-model-very-long-name-2026'],enabled:true};
  const json = (method, body) => ({method, headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  const saved = await fetch(api+'models/providers/mobile', json('PUT',provider));
  assert.ok(saved.ok, await saved.text());
  const title = '一段很长的会话标题'.repeat(5);
  const conv = await (await fetch(api+'conversations',json('POST',{title}))).json();
  const page = await browser.newPage({viewport:{width:375,height:760},hasTouch:true,serviceWorkers:'block'});
  page.setDefaultTimeout(4500);
  const errors = [];
  page.on('pageerror',e=>errors.push(e.message));
  await page.goto(url);
  await page.waitForFunction(()=>window.auraGetSessionContext()?.queueSynced);
  const trigger = page.locator('#composeModelBtn');
  const drawer = page.getByRole('dialog',{name:'切换模型',exact:true});
  const prompt = page.locator('#promptInput');
  await prompt.fill('保留输入');
  await trigger.tap();
  const search = drawer.getByRole('searchbox',{name:'搜索模型'});
  await search.fill('不匹配');
  await drawer.getByText('没有匹配的模型').waitFor();
  await search.fill('MOON-model');
  const option = drawer.getByRole('group',{name:'Aura',exact:true}).getByRole('button',{name:/moon-model/});
  const execution = '**/conversations/' + conv.id + '/execution';
  await page.route(execution, route => route.fulfill({status:409, json:{error:'请等待本轮结束'}}), {times:1});
  await option.tap();
  await drawer.getByText('请等待本轮结束').waitFor();
  assert.equal(await search.inputValue(), 'MOON-model');
  assert.equal(await option.getAttribute('aria-pressed'),'false');
  await option.tap();
  await drawer.waitFor({state:'hidden'});
  await page.waitForFunction(()=>document.querySelector('#composeModelBtn').textContent.includes('moon-model'));
  assert.equal(await prompt.inputValue(),'保留输入');
  const rows = (await (await fetch(api+'conversations')).json()).conversations;
  assert.equal(rows.length,1);
  assert.equal(rows[0].id,conv.id);
  assert.deepEqual(rows[0].model_target,{provider_id:'mobile',model:'moon-model-very-long-name-2026'});
  await page.setViewportSize({width:320,height:640});
  const send = await page.locator('#sendBtn').boundingBox();
  const modelButton = await trigger.boundingBox();
  assert.ok(send.x > modelButton.x + modelButton.width && Math.abs(send.y - modelButton.y) < 5, '窄屏发送键应保持在模型右侧');
  await trigger.tap();
  assert.equal(await option.getAttribute('aria-pressed'),'true');
  await drawer.getByRole('button',{name:'执行引擎',exact:true}).tap();
  await page.locator('#hubPaneEngines').getByRole('button',{name:'应用到当前对话'}).waitFor();
  await page.locator('#closeModelHub').tap();
  await page.locator('#openSettings').tap();
  await page.locator('#hubOrbitStrip .orbit-chip').first().waitFor();
  assert.equal(await page.locator('#hubOrbitStrip .orbit-chip').count(),14);
  await page.locator('#closeModelHub').tap();
  await trigger.tap();
  let release;
  const wait = new Promise(resolve => { release = resolve; });
  await page.route(execution, async route => { await wait; await route.continue(); }, {times:1});
  await drawer.getByRole('button',{name:/跟随模型星系/}).tap();
  await drawer.getByText('正在切换模型…').waitFor();
  await drawer.getByRole('button',{name:'关闭模型选择'}).tap();
  const locked = await trigger.isDisabled();
  release();
  assert.ok(locked, '关闭后仍需防止重复提交');
  await page.waitForFunction(()=>!document.querySelector('#composeModelBtn').disabled);
  await trigger.tap();
  assert.equal(await drawer.getByRole('button',{name:/跟随模型星系/}).getAttribute('aria-pressed'),'true');
  await page.setViewportSize({width:1280,height:850});
  await drawer.waitFor({state:'hidden'});
  await trigger.click();
  await search.fill('moon-model');
  await option.click();
  await drawer.waitFor({state:'hidden'});
  await page.waitForFunction(()=>document.querySelector('#composeModelBtn').textContent.includes('moon-model'));
  await trigger.click();
  assert.equal(await option.getAttribute('aria-pressed'),'true');
  await search.press('Escape');
  await drawer.waitFor({state:'hidden'});
  assert.equal(await trigger.evaluate(el=>el===document.activeElement),true);
  await trigger.click();
  await drawer.getByRole('button',{name:'执行引擎',exact:true}).click();
  await page.locator('#hubPaneEngines').getByRole('button',{name:'应用到当前对话'}).waitFor();
  await page.locator('#closeModelHub').click();
  await page.locator('#tabRuns').click();
  assert.equal(await page.getByRole('dialog',{name:'对话详情'}).count(),0);
  assert.ok(await page.locator('#inspectorResize').isVisible());
  await page.setViewportSize({width:390,height:800});
  const details = page.getByRole('dialog',{name:'对话详情'});
  await details.getByRole('tab',{name:'运行记录'}).waitFor();
  await page.setViewportSize({width:1280,height:850});
  await details.waitFor({state:'hidden'});
  await page.locator('#tabChat').click();
  await prompt.focus();
  await prompt.press('End');
  await prompt.press('A');
  assert.equal(await prompt.inputValue(),'保留输入A');
  assert.deepEqual(errors, []);
});

test('Codex App Server 与 Web 共享引擎目录、流式消息、历史和中断', {timeout: 35000}, async t => {
  const mock = await startControlledOpenAI(t);
  const { url, dir, browser, bin } = await launchQueueHost(t, mock.url);
  const provider = {preset_id:'kimi',name:'本地测试',protocol:'openai',base_url:mock.url,api_key:'fixture-key',
    default_model:'test/a',models:['test/a','test/b'],enabled:true};
  const put = await fetch(url+'/api/v1/models/providers/fixture',{method:'PUT',body:JSON.stringify(provider)});
  assert.equal(put.status,200);
  const app = spawn(bin,['app-server','--listen','stdio://'], {cwd:dir,env:{...process.env,AURA_URL:url,AURA_TOKEN_FILE:'',HOME:dir}});
  const lines = createInterface({input:app.stdout})[Symbol.asyncIterator]();
  t.after(() => {app.stdin.end();app.kill();});
  const events = [];
  let seq = 0;
  async function until(match) {
    for (;;) {
      const {value,done} = await lines.next();
      assert.equal(done,false,'app-server 意外退出');
      const frame = JSON.parse(value);
      if (frame.method) events.push(frame);
      if (match(frame)) return frame;
    }
  }
  async function request(method,params={},fail=false) {
    const id = ++seq;
    app.stdin.write(JSON.stringify({id,method,params})+'\n');
    const reply = await until(frame => frame.id===id);
    if (fail) {assert.ok(reply.error?.message);return;}
    assert.equal(reply.error,undefined,JSON.stringify(reply.error));
    return reply.result;
  }
  const init = await request('initialize');
  assert.match(init.userAgent,/aura/);
  const {data} = await request('model/list');
  assert.ok(data.some(m=>m.id==='builtin/fixture/test/b'));
  assert.equal(new Set(data.map(m=>m.id)).size,data.length);
  assert.ok(!JSON.stringify(data).includes('fixture-key'));
  await request('thread/start',{model:'bad'},true);
  const {thread} = await request('thread/start',{model:'builtin/fixture/test/b'});
  const threadId = thread.id;
  const page = await browser.newPage({viewport:{width:1080,height:840}});
  await page.goto(url);
  await page.waitForFunction(()=>window.auraGetSessionContext()?.queueSynced);
  await page.locator('#composeModelBtn').click();
  const picker = page.locator('#modelSheet');
  await picker.locator('button[aria-pressed=true]').filter({hasText:'test/b'}).waitFor();
  assert.equal(await picker.locator('#modelChoices button').count(),data.length);
  await page.locator('#closeModelSheet').click();
  const input = [{type:'text',text:'Desktop 的原文'}];
  const {turn} = await request('turn/start',{threadId,input});
  await until(f=>f.method==='turn/completed' && f.params.turn.id===turn.id);
  assert.ok(events.some(e=>e.method==='item/agentMessage/delta' && e.params.delta.includes('reply-#1')));
  assert.ok(events.some(e=>e.method==='item/completed' && e.params.item.text==='reply-#1' && e.params.completedAtMs>0));
  await page.locator('#timeline').getByText('reply-#1',{exact:true}).waitFor();
  assert.equal(mock.getRequests()[0].model,'test/b');
  await request('thread/unsubscribe',{threadId});
  await page.locator('#promptInput').fill('Web 的原文');
  await page.locator('#sendBtn').click();
  await page.locator('#timeline').getByText('reply-#2',{exact:true}).waitFor();
  const resumed = await request('thread/resume',{threadId});
  assert.equal(resumed.thread.turns.length,2);
  assert.equal(resumed.thread.turns[1].items[0].content[0].text,'Web 的原文');
  const held = mock.hold(3);
  const running = await request('turn/start',{threadId,input,model:'builtin/fixture/test/a'});
  await held;
  await request('turn/interrupt',{threadId,turnId:turn.id},true);
  await request('turn/interrupt',{threadId,turnId:running.turn.id});
  const end = await until(f=>f.method==='turn/completed' && f.params.turn.id===running.turn.id);
  mock.release(3);
  assert.equal(end.params.turn.status,'interrupted');
  assert.equal(mock.getRequests()[2].model,'test/a');
  const fork = await request('thread/fork',{threadId});
  assert.notEqual(fork.thread.id,threadId);
  assert.equal(fork.thread.turns.length,3);
  const list = await request('thread/list');
  assert.equal(list.data.length,2);
  app.stdin.end();
  assert.equal((await once(app,'exit'))[0],0);
});
