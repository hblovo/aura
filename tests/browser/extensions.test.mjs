import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { chmod, copyFile, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import http from 'node:http';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { chromium, webkit } from 'playwright';

test('扩展中心和对话技能引用', async t => {
  for (const mobile of [false,true]) await t.test(mobile?'手机触控':'桌面键盘',async t=>{
    const { url, browser } = await launchTestHost(t, async put => {
      await put('AGENTS.md', '请先读取项目说明。');
      await put('.agents/skills/review/SKILL.md', '---\nname: review\ndescription: 审查工作区变更\n---\nREVIEW_BODY');
      await put('config/memory/user/MEMORY.md', '偏好简短回复');
      await put('config/plugins/docs/.aura-plugin/plugin.yaml', 'name: docs\nversion: "2.1"\ndescription: 项目文档工具\n');
      await put('config/plugins/docs/skills/check/SKILL.md', '---\nname: check\ndescription: 检查项目文档\n---\nCHECK_BODY');
      await put('config/hooks/read.yaml','hooks:\n  PreToolUse:\n    - matcher: read_file\n      hooks: [{type: command, command: "echo PRIVATE_GUARD"}]\n');
      await put('config/mcp_servers/notes.yaml','id: notes\ntype: stdio\ncommand: missing-test-executable\nenv: {TOKEN: PRIVATE_ENV}\n');
    });
    const page = await browser.newPage({viewport:{width:mobile?390:1280,height:830},isMobile:mobile,hasTouch:mobile,colorScheme:mobile?'dark':'light'});
    t.after(()=>page.close());
    page.setDefaultTimeout(4000);
    const errors=[];
    page.on('pageerror',error=>errors.push(error.message));
    await page.goto(url);
    const button = name=>page.getByRole('button',{name,exact:true});
    const input=page.getByRole('textbox',{name:'消息',exact:true});
    // 两种布局都从空工作区启动，等待会话初始化完成后再操作侧栏。
    await page.locator('#promptInput:not([readonly])').waitFor({state:'visible', timeout:10000});
    if (mobile) await button('会话侧栏').tap();
    await button('扩展中心').click({timeout:10000});
    const dialog=page.getByRole('dialog',{name:'扩展中心'});
    await dialog.getByText('审查工作区变更').waitFor();
    const data=await (await fetch(url+'/api/v1/extensions')).text();
    assert.doesNotMatch(data,/PRIVATE_ENV|PRIVATE_GUARD|CHECK_BODY/);
    assert.equal(await dialog.evaluate(el=>el.scrollWidth<=el.clientWidth && el.getBoundingClientRect().right<=visualViewport.width+1 && visualViewport.offsetLeft===0),true);
    await button('Hook').click();
    await dialog.getByText('PreToolUse',{exact:true}).waitFor();
    await button('MCP').click();
    await dialog.getByText('stdio · 可选').waitFor();
    await button('上下文').click();
    await dialog.getByText(/偏好简短回复/).waitFor();
    await dialog.getByText(/请先读取项目说明/).waitFor();
    await button('插件').click();
    await dialog.getByText('项目文档工具').waitFor();
    await button('技能').click();
    await dialog.getByRole('searchbox').fill('文档');
    await dialog.getByText('查看指令',{exact:true}).click();
    await dialog.getByText(/CHECK_BODY/).waitFor();
    await button('引用 docs:check').click();
    assert.equal(await input.inputValue(),'/docs:check ');
    assert.equal(await input.evaluate(el=>document.activeElement===el),true);
    await input.fill('链接 https://aura.local/');
    assert.equal(await page.getByRole('listbox',{name:'匹配的技能'}).isVisible(),false);
    await input.fill('/');
    await page.getByRole('option',{name:/docs:check/}).waitFor();
    await input.press('ArrowDown');
    await input.press('Tab');
    assert.equal(await input.inputValue(),'/review ');
    const prompt = mobile ? '手机审查' : '桌面审查';
    await input.fill(prompt+' /re');
    const option=page.getByRole('option',{name:/review/});
    await option.waitFor();
    await input.press('Escape');
    assert.equal(await input.inputValue(),prompt+' /re');
    await input.press('v');
    await option.waitFor();
    if(mobile) await option.tap(); else await input.press('Enter');
    assert.equal(await input.inputValue(),prompt+' /review ');
    if(mobile){
      await button('发送消息').tap();
    }else await input.press('Enter');
    await page.waitForFunction(()=>document.querySelector('#promptInput').value==='');
    await page.locator('#timeline').getByText(prompt+' /review',{exact:true}).last().waitFor();
    const {conversations}=await (await fetch(url+'/api/v1/conversations')).json();
    const snap=await (await fetch(url+'/api/v1/conversations/'+conversations[0].id)).json();
    assert.match(snap.items.filter(i=>i.message?.role==='user').at(-1).message.input_context,/REVIEW_BODY/);
    assert.deepEqual(errors,[]);
  });
});

// 启动一个本地两页 MCP Streamable HTTP 测试服务，支持按路径注入可控延迟并记录工具调用次数。
async function startMockMCPServer() {
  let toolCalls = 0;
  let slowDelayMs = 0;
  let slowStartedResolve = null;
  let slowAbortedCount = 0;
  const server = http.createServer(async (req, res) => {
    if (req.method === 'DELETE' || req.method === 'GET') {
      res.writeHead(200).end();
      return;
    }
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = JSON.parse(Buffer.concat(chunks).toString('utf8'));
    if (body.method === 'notifications/initialized') {
      res.writeHead(202).end();
      return;
    }
    if (req.url === '/slow' && body.method === 'tools/list' && slowDelayMs > 0) {
      if (slowStartedResolve) {
        slowStartedResolve();
        slowStartedResolve = null;
      }
      let aborted = false;
      res.on('close', () => {
        if (!res.writableEnded) {
          aborted = true;
          slowAbortedCount++;
        }
      });
      await delay(slowDelayMs);
      if (aborted || res.destroyed) return;
    }
    let result = {};
    if (body.method === 'initialize') {
      result = {
        protocolVersion: '2025-03-26',
        capabilities: { tools: {} },
        serverInfo: { name: 'mock-mcp', version: '1.0' },
      };
    } else if (body.method === 'tools/list') {
      const cursor = body.params?.cursor || '';
      if (!cursor) {
        result = {
          tools: [{
            name: 'search_docs',
            description: 'Search project docs',
            inputSchema: { type: 'object', properties: { query: { type: 'string' } }, required: ['query'] },
          }],
          nextCursor: 'page-2',
        };
      } else {
        result = {
          tools: [{
            name: 'format_md',
            description: 'Format markdown table',
            inputSchema: { type: 'object', properties: { text: { type: 'string' } } },
          }],
        };
      }
    } else if (body.method === 'tools/call') {
      toolCalls++;
      result = { content: [{ type: 'text', text: 'called' }] };
    }
    res.writeHead(200, { 'Content-Type': 'application/json', 'Mcp-Session-Id': 'mock-session-1' });
    res.end(JSON.stringify({ jsonrpc: '2.0', id: body.id, result }));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const base = `http://127.0.0.1:${server.address().port}`;
  return {
    server,
    url: base + '/mcp',
    slowUrl: base + '/slow',
    getToolCalls: () => toolCalls,
    getSlowAbortedCount: () => slowAbortedCount,
    setSlowDelay: ms => { slowDelayMs = ms; },
    waitSlowStart: () => new Promise(resolve => { slowStartedResolve = resolve; }),
  };
}

// 启动一个可控阻塞的本地 OpenAI 兼容模拟模型服务，用于真实运行中轮次端到端测试。
async function startMockOpenAIServer() {
  const requests = [];
  let holdNext = false;
  let startedResolve = null;
  let releaseResolve = null;
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : {};
    requests.push(body);
    if (holdNext) {
      holdNext = false;
      if (startedResolve) {
        startedResolve();
        startedResolve = null;
      }
      await new Promise(resolve => {
        releaseResolve = resolve;
      });
    }
    const text = 'mock reply #' + requests.length;
    if (body.stream) {
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      const chunk = {
        id: 'chatcmpl-mock-' + requests.length,
        object: 'chat.completion.chunk',
        choices: [{ index: 0, delta: { role: 'assistant', content: text }, finish_reason: null }],
      };
      const done = {
        id: 'chatcmpl-mock-' + requests.length,
        object: 'chat.completion.chunk',
        choices: [{ index: 0, delta: {}, finish_reason: 'stop' }],
      };
      res.end(`data: ${JSON.stringify(chunk)}\n\ndata: ${JSON.stringify(done)}\n\ndata: [DONE]\n\n`);
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({
      id: 'chatcmpl-mock-' + requests.length,
      object: 'chat.completion',
      choices: [{
        index: 0,
        message: { role: 'assistant', content: text },
        finish_reason: 'stop',
      }],
    }));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  return {
    server,
    url: `http://127.0.0.1:${server.address().port}/v1`,
    getRequests: () => requests,
    holdNextTurn: () => {
      holdNext = true;
      return new Promise(resolve => { startedResolve = resolve; });
    },
    releaseTurn: () => {
      if (releaseResolve) {
        releaseResolve();
        releaseResolve = null;
      }
    },
  };
}

async function launchTestHost(t, setupFiles, { mcp = false, model = false, loginFixture = false } = {}) {
  const root = fileURLToPath(new URL('../../', import.meta.url));
  const dir = await mkdtemp(path.join(tmpdir(), 'aura-web-ext-'));
  let host, browser, mockMCP, mockOpenAI;
  // 浏览器和运行时退出前仍可能产生会话写入，最后才能删除工作区。
  t.after(async () => {
    mockOpenAI?.releaseTurn();
    try {
      await browser?.close();
    } finally {
      try {
        if (host?.pid && host.exitCode === null && host.signalCode === null) {
          const exited = once(host, 'exit');
          host.kill('SIGTERM');
          await exited;
        }
      } finally {
        for (const mock of [mockMCP, mockOpenAI]) {
          if (mock) await new Promise(resolve => mock.server.close(resolve));
        }
        await rm(dir, { recursive: true, force: true });
      }
    }
  });
  const bin = loginFixture ? path.join(dir,'aura') : process.env.AURA_TEST_BINARY || path.join(dir, 'aura');
  if (!process.env.AURA_TEST_BINARY) execFileSync('go', ['build', '-o', bin, './cmd/aura'], { cwd: root });
  else if (loginFixture) await copyFile(process.env.AURA_TEST_BINARY,bin);
  async function put(file, text) {
    await mkdir(path.dirname(path.join(dir, file)), { recursive: true });
    await writeFile(path.join(dir, file), text);
  }
  if (mcp) mockMCP = await startMockMCPServer();
  if (model) mockOpenAI = await startMockOpenAIServer();
  await setupFiles(put, dir, mockMCP);
  const extraEnv = mockOpenAI ? {
    AURA_API_KEY: 'test-live-key',
    AURA_BASE_URL: mockOpenAI.url,
    AURA_MODEL: 'mock-model',
  } : {};

  const listener = createServer().listen(0, '127.0.0.1');
  await once(listener, 'listening');
  const addr = '127.0.0.1:' + listener.address().port;
  await new Promise(resolve => listener.close(resolve));
  const url = 'http://' + addr;
  host = spawn(bin, ['serve', '--addr', addr, '--no-local-auth'], {
    cwd: dir,
    env: { ...process.env, HOME: dir, AURA_CONFIG_DIR: path.join(dir, 'config'), XDG_CONFIG_HOME: dir, AURA_API_KEY: '', ...extraEnv },
    stdio: 'ignore',
  });
  for (let retry = 0; retry < 100; retry++) {
    if ((await fetch(url + '/api/v1/health').catch(() => null))?.ok) break;
    await delay(50);
  }
  browser = process.env.AURA_BROWSER === 'webkit' ? await webkit.launch()
    : await chromium.launch({ executablePath: process.env.AURA_CHROMIUM_PATH });
  return { url, put, browser, mockMCP, mockOpenAI };
}

test('触屏回车换行、长草稿滚动与发送失败保留草稿', async t => {
  const { url, browser } = await launchTestHost(t, async put => {
    await put('.agents/skills/review/SKILL.md', '---\nname: review\ndescription: 审查工作区变更\n---\nREVIEW_BODY');
  });
  // 使用 serviceWorkers: 'block' 确保 WebKit 下 page.route 拦截真实生效。
  const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 390, height: 830 }, isMobile: true, hasTouch: true });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('dialog', d => d.accept());
  await page.goto(url);

  const input = page.getByRole('textbox', { name: '消息', exact: true });
  const sendBtn = page.getByRole('button', { name: '发送消息', exact: true });
  assert.equal(await input.getAttribute('enterkeyhint'), 'enter');

  // 连续两次换行与光标中间换行。
  await input.click();
  await input.type('第一行');
  await input.press('Enter');
  await input.press('Enter');
  await input.type('第三行');
  assert.equal(await input.inputValue(), '第一行\n\n第三行');
  await input.evaluate(el => el.setSelectionRange(3, 3));
  await input.press('Enter');
  assert.equal(await input.inputValue(), '第一行\n\n\n第三行');

  // 触控候选展开时按 Enter 关闭候选并插入换行，不发送。
  await input.fill('草稿 /re');
  await page.getByRole('option', { name: /review/ }).waitFor();
  await input.press('Enter');
  assert.equal(await page.getByRole('listbox', { name: '匹配的技能' }).isVisible(), false);
  assert.equal(await input.inputValue(), '草稿 /re\n');

  // 长多行文本受高度上限约束，内部可滚动且发送按钮仍在可视区域内。
  await input.fill(Array.from({ length: 18 }, (_, i) => `第 ${i + 1} 行内容`).join('\n'));
  const layout = await page.evaluate(() => {
    const el = document.querySelector('#promptInput');
    const btn = document.querySelector('#sendBtn');
    const ir = el.getBoundingClientRect();
    const br = btn.getBoundingClientRect();
    return {
      height: ir.height,
      scrollHeight: el.scrollHeight,
      btnBottom: br.bottom,
      viewportHeight: window.visualViewport?.height || window.innerHeight,
    };
  });
  assert.ok(layout.height <= 185, `textarea height ${layout.height} should be bounded`);
  assert.ok(layout.scrollHeight > layout.height, 'long draft should scroll internally');
  assert.ok(layout.btnBottom <= layout.viewportHeight + 1, 'send button must stay visible in viewport');

  // 发送失败（显式断言拦截响应 500）时必须保留草稿。
  await input.fill('第一行\n第二行');
  let intercepted500 = 0;
  await page.route('**/messages', route => {
    intercepted500++;
    return route.fulfill({ status: 500, body: 'server error' });
  });
  const failResp = page.waitForResponse(r => r.url().endsWith('/messages') && r.status() === 500);
  await sendBtn.tap();
  assert.equal((await failResp).status(), 500);
  assert.equal(intercepted500, 1);
  await page.waitForFunction(() => !document.querySelector('#sendBtn').disabled);
  assert.equal(await input.inputValue(), '第一行\n第二行');
  await page.unroute('**/messages');

  // 恢复正常后点击发送，服务端仅新增一条带原始换行的消息。
  await sendBtn.tap();
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');
  // 202 表示输入已入队，等到时间线收到用户消息再检查快照。
  await page.locator('#timeline').getByText('第一行\n第二行', { exact: true }).waitFor();
  const { conversations } = await (await fetch(url + '/api/v1/conversations')).json();
  assert.equal(conversations.length, 1);
  const snap = await (await fetch(url + '/api/v1/conversations/' + conversations[0].id)).json();
  const userMsgs = snap.items.filter(i => i.message?.role === 'user');
  assert.equal(userMsgs.length, 1);
  assert.equal(userMsgs[0].message.text, '第一行\n第二行');
  assert.deepEqual(errors, []);
});

test('桌面输入、中文 IME 组词与 Safari 229 防误发', async t => {
  const { url, browser } = await launchTestHost(t, async put => {
    await put('.agents/skills/review/SKILL.md', '---\nname: review\ndescription: 审查工作区变更\n---\nREVIEW_BODY');
  });
  const page = await browser.newPage({ viewport: { width: 520, height: 760 }, isMobile: false, hasTouch: false });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(url);

  const input = page.getByRole('textbox', { name: '消息', exact: true });
  assert.notEqual(await input.getAttribute('enterkeyhint'), 'enter');

  // 1. 桌面普通输入下，isComposing=true 与 Safari keyCode=229 均不得发送。
  await input.fill('中文组词中');
  await input.evaluate(el => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }));
    const safariEv = new KeyboardEvent('keydown', { key: 'Enter', isComposing: false, bubbles: true, cancelable: true });
    Object.defineProperty(safariEv, 'keyCode', { value: 229 });
    el.dispatchEvent(safariEv);
  });
  assert.equal(await input.inputValue(), '中文组词中');
  assert.equal((await (await fetch(url + '/api/v1/conversations')).json()).conversations.length, 0);

  // 2. 桌面技能候选展开时，isComposing=true 与 keyCode=229 不得误接受或误发。
  await input.click();
  await input.fill('请看 /re');
  await page.getByRole('option', { name: /review/ }).waitFor();
  await input.evaluate(el => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }));
    const safariEv = new KeyboardEvent('keydown', { key: 'Enter', isComposing: false, bubbles: true, cancelable: true });
    Object.defineProperty(safariEv, 'keyCode', { value: 229 });
    el.dispatchEvent(safariEv);
  });
  assert.equal(await input.inputValue(), '请看 /re');
  assert.equal((await (await fetch(url + '/api/v1/conversations')).json()).conversations.length, 0);

  // 3. 组词结束后 Enter 接受技能（不发送），Shift+Enter 换行，再按 Enter 在窄桌面窗口发送。
  await input.press('Enter');
  assert.equal(await input.inputValue(), '请看 /review ');
  await input.press('Shift+Enter');
  await input.type('补充说明');
  assert.equal(await input.inputValue(), '请看 /review \n补充说明');
  await input.press('Enter');
  await page.waitForFunction(() => document.querySelector('#promptInput').value === '');
  await page.locator('#timeline').getByText('请看 /review \n补充说明', { exact: true }).waitFor();
  assert.deepEqual(errors, []);
});

test('MCP 两页发现、乱序 HTTP/WS 防覆盖、Schema、配置过期与取消验证', async t => {
  let stdioMarker = '';
  const { url, put, browser, mockMCP } = await launchTestHost(t, async (write, dir, mockMCP) => {
    stdioMarker = path.join(dir, 'stdio-spawned.flag');
    await write('config/mcp_servers/docs.yaml', `id: docs\ntype: http\nurl: ${mockMCP.url}\nstartup_timeout_seconds: 5\n`);
    await write('config/mcp_servers/slow.yaml', `id: slow\ntype: http\nurl: ${mockMCP.slowUrl}\nstartup_timeout_seconds: 5\n`);
    await write('config/mcp_servers/filtered.yaml', `id: filtered\ntype: http\nurl: ${mockMCP.url}\ntools: [only_missing]\nstartup_timeout_seconds: 5\n`);
    await write('config/mcp_servers/stdio-notes.yaml', `id: stdio-notes\ntype: stdio\ncommand: /bin/sh\nargs: ['-c', 'echo spawned > ${stdioMarker}']\n`);
  }, { mcp: true });

  // 显式创建两个独立会话。
  const convA = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '会话A' }),
  })).json();
  const convB = await (await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '会话B' }),
  })).json();

  const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(url);

  const button = name => page.getByRole('button', { name, exact: true });
  const dialog = page.getByRole('dialog', { name: '扩展中心' });
  await page.locator('#history button', { hasText: '会话A' }).click();
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '会话A');

  await button('扩展中心').click();
  await button('MCP').click();
  await dialog.getByText('将启动本机进程').waitFor();
  await dialog.getByText('尚未检查', { exact: true }).first().waitFor();

  // 打开目录不得启动任何 stdio 进程。
  const fs = await import('node:fs');
  assert.equal(fs.existsSync(stdioMarker), false, 'opening catalog must not spawn stdio process');

  // 1. P2-01 回归：延迟第一次 HTTP 响应（2 项），期间修改白名单并由另一客户端重新发现（WS 推送 1 项），再放行旧 HTTP 响应，UI 必须保持最新 1 项。
  let releaseDelayedHTTP;
  let resolveHTTPFulfilled;
  const httpFulfilled = new Promise(resolve => { resolveHTTPFulfilled = resolve; });
  const httpHeld = new Promise(resolve => {
    page.route(`**/api/v1/conversations/${convA.id}/mcp/docs/discover`, async route => {
      const response = await route.fetch();
      resolve();
      await new Promise(r => { releaseDelayedHTTP = r; });
      await route.fulfill({ response });
      resolveHTTPFulfilled();
    });
  });
  await button('检查工具 docs').click();
  await httpHeld;
  // HTTP 尚未返回期间，WebSocket 已先行同步 2 项工具清单，验证两页工具、Schema 展开与零调用。
  await dialog.getByText('查看工具清单（2 项）').waitFor();
  await dialog.getByText('查看工具清单（2 项）').click();
  await dialog.getByText('mcp__docs__search_docs').waitFor();
  await dialog.getByText('mcp__docs__format_md').waitFor();
  await dialog.getByText('输入参数说明').first().click();
  await dialog.getByText(/"query"/).waitFor();
  assert.equal(mockMCP.getToolCalls(), 0);

  const toolSearch = dialog.getByRole('searchbox', { name: '搜索 docs 的工具' });
  await toolSearch.fill('format');
  await dialog.getByText('mcp__docs__format_md').waitFor();
  assert.equal(await dialog.getByText('mcp__docs__search_docs').isVisible(), false);
  await toolSearch.fill('');

  // T2 & T3：修改白名单仅留 1 项，客户端 B 触发发现，WS 推送 1 项到客户端 A。
  await put('config/mcp_servers/docs.yaml', `id: docs\ntype: http\nurl: ${mockMCP.url}\ntools: [search_docs]\nstartup_timeout_seconds: 5\n`);
  const clientBResp = await fetch(`${url}/api/v1/conversations/${convA.id}/mcp/docs/discover`, { method: 'POST' });
  assert.equal(clientBResp.status, 200);
  await dialog.getByText('查看工具清单（1 项）').waitFor();

  // T4：放行客户端 A 延迟的旧 HTTP（2 项）响应，按钮解锁后 UI 仍必须保持 1 项且与服务端快照一致。
  releaseDelayedHTTP();
  await httpFulfilled;
  await page.unroute(`**/api/v1/conversations/${convA.id}/mcp/docs/discover`);
  await dialog.getByText('上次发现 1 项', { exact: true }).waitFor();
  assert.equal(await dialog.getByText('上次发现 2 项', { exact: true }).isVisible(), false);

  // 2. 全部被白名单过滤提示。
  await button('检查工具 filtered').click();
  await dialog.getByText('上次发现 0 项', { exact: true }).waitFor();
  await dialog.getByText(/已全部被白名单过滤/).waitFor();

  // 3. 页面重连后恢复该会话的发现状态，且配置修改后标记「配置已变更」。
  await page.reload();
  await page.locator('#history button', { hasText: '会话A' }).click();
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '会话A');
  await put('config/mcp_servers/docs.yaml', `id: docs\ntype: http\nurl: ${mockMCP.url}\nrequired: true\nstartup_timeout_seconds: 5\n`);
  await button('扩展中心').click();
  await button('MCP').click();
  await dialog.getByText('上次发现 1 项', { exact: true }).waitFor();
  await dialog.getByText('配置已变更', { exact: true }).waitFor();

  // 4. 发现进行期间关闭面板应中止请求，显式断言服务端实际收到取消。
  mockMCP.setSlowDelay(3000);
  const abortedBefore = mockMCP.getSlowAbortedCount();
  const slowStarted = mockMCP.waitSlowStart();
  await button('检查工具 slow').click();
  await dialog.getByText('检查中', { exact: true }).waitFor();
  await slowStarted;
  await button('关闭扩展中心').click();
  await page.waitForFunction(() => !document.querySelector('#extensionDialog').open);
  for (let i = 0; i < 40 && mockMCP.getSlowAbortedCount() <= abortedBefore; i++) {
    await delay(25);
  }
  assert.ok(mockMCP.getSlowAbortedCount() > abortedBefore, 'closing dialog must abort in-flight MCP discovery on server');

  // 5. 发现进行期间切换会话，晚到响应不得污染目标会话 B。
  mockMCP.setSlowDelay(400);
  await page.locator('#history button', { hasText: '会话A' }).click();
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '会话A');
  await button('扩展中心').click();
  await button('MCP').click();
  const secondSlowStarted = mockMCP.waitSlowStart();
  await button('检查工具 slow').click();
  await secondSlowStarted;
  await button('关闭扩展中心').click();
  await page.locator('#history button', { hasText: '会话B' }).click();
  await page.waitForFunction(() => document.querySelector('#crumb').textContent === '会话B');
  await delay(500);
  await button('扩展中心').click();
  await button('MCP').click();
  assert.equal(await dialog.getByText('上次发现 1 项', { exact: true }).isVisible(), false);
  const snapB = await (await fetch(url + '/api/v1/conversations/' + convB.id)).json();
  assert.equal((snapB.mcp_servers || []).length, 0);
  assert.deepEqual(errors, []);
});

async function setDocsEnabled(url, enabled) {
  const catalogURL = url + '/api/v1/extensions';
  const { version } = await (await fetch(catalogURL)).json();
  const result = await fetch(catalogURL + '/plugins/docs/enabled', {
    method: 'PUT', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ enabled, version }),
  });
  assert.equal(result.status, 200);
}

test('插件启停、409 刷新、写入后断网核对、失败保留草稿提示与损坏自救', async t => {
  const { url, put, browser } = await launchTestHost(t, async (write, dir, mockMCP) => {
    await write('config/plugins/docs/.aura-plugin/plugin.yaml',
      'name: docs\nversion: "2.1"\ndescription: 项目文档工具\n' +
      'hooks:\n  PreToolUse:\n    - matcher: read_file\n      hooks: [{type: command, command: "echo ok"}]\n' +
      'mcp_servers:\n  - id: plugin-docs\n    type: http\n    url: ' + mockMCP.url + '\n');
    await write('config/plugins/docs/skills/check/SKILL.md', '---\nname: check\ndescription: 检查项目文档\n---\nCHECK_BODY');
  }, { mcp: true });

  await fetch(url + '/api/v1/conversations', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title: '插件测试' }),
  });

  const page = await browser.newPage({ serviceWorkers: 'block', viewport: { width: 1280, height: 830 } });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('dialog', d => d.accept());
  await page.goto(url);

  const button = name => page.getByRole('button', { name, exact: true });
  const input = page.getByRole('textbox', { name: '消息', exact: true });
  const dialog = page.getByRole('dialog', { name: '扩展中心' });

  // 1. 取消停用确认保持启用；确认停用后草稿保留并提示失效。
  await input.fill('/docs:check 请检查文档');
  await button('扩展中心').click();
  await button('插件').click();
  await dialog.getByText('1 项技能 · 1 个 Hook · 1 个 MCP').waitFor();
  await button('停用 docs').click();
  await button('取消停用 docs').click();
  await dialog.getByText('已启用', { exact: true }).waitFor();

  await button('停用 docs').click();
  await dialog.getByText(/停用后将移除 1 项技能、1 个 Hook、1 个 MCP 服务/).waitFor();
  await button('确认停用 docs').click();
  await dialog.getByText('已停用', { exact: true }).waitFor();
  await button('关闭扩展中心').click();
  assert.equal(await input.inputValue(), '/docs:check 请检查文档');
  await page.locator('#composerSkillNotice').getByText(/\/docs:check 已失效/).waitFor();

  // 发送前技能有效，提交期间另一客户端停用插件。发送失败后必须保留草稿并重新校验。
  await setDocsEnabled(url, true);
  let intercepted500 = 0;
  await page.route('**/messages', async route => {
    intercepted500++;
    await setDocsEnabled(url, false);
    return route.fulfill({ status: 500, body: 'send failed' });
  });
  const failSend = page.waitForResponse(r => r.url().endsWith('/messages') && r.status() === 500);
  await button('发送消息').click();
  assert.equal((await failSend).status(), 500);
  assert.equal(intercepted500, 1);
  await page.waitForFunction(() => !document.querySelector('#sendBtn').disabled);
  assert.equal(await input.inputValue(), '/docs:check 请检查文档');
  await page.locator('#composerSkillNotice').getByText(/docs:check 已失效/).waitFor();
  await page.unroute('**/messages');

  // 3. 409 版本冲突自动刷新：外部抢先启用 docs，页面持旧版本点击启用触发 409 并刷新为已启用。
  await button('扩展中心').click();
  await button('插件').click();
  await button('启用 docs').waitFor();
  await setDocsEnabled(url, true);
  const conflict = page.waitForResponse(r => r.url().endsWith('/plugins/docs/enabled') && r.status() === 409);
  await button('启用 docs').click();
  await conflict;
  await dialog.getByText(/刷新/).waitFor();
  await dialog.getByText('已启用', { exact: true }).waitFor();

  // 4. 请求发出前网络中断：先重查状态，发现服务端仍启用并提示用户。
  await page.route('**/api/v1/extensions/plugins/docs/enabled', route => route.abort('failed'));
  await button('停用 docs').click();
  await button('确认停用 docs').click();
  await dialog.getByText(/网络中断，已重新查询最新状态/).waitFor();
  await dialog.getByText('已启用', { exact: true }).waitFor();
  await page.unroute('**/api/v1/extensions/plugins/docs/enabled');

  // 5. 写入已成功落盘但响应丢失：客户端自动重查后确认变更已生效并同步为「已停用」。
  await page.route('**/api/v1/extensions/plugins/docs/enabled', async route => {
    const resp = await route.fetch();
    assert.equal(resp.status(), 200);
    await route.abort('failed');
  });
  await button('停用 docs').click();
  await button('确认停用 docs').click();
  await dialog.getByText(/网络中断后已核对状态：插件 docs 已停用/).waitFor();
  await dialog.getByText('已停用', { exact: true }).waitFor();
  await page.unroute('**/api/v1/extensions/plugins/docs/enabled');

  // 6. 损坏插件自救。
  await put('config/plugins/broken/.aura-plugin/plugin.yaml', 'name: [broken');
  await button('刷新扩展').click();
  await dialog.getByText('清单错误', { exact: true }).waitFor();
  await button('停用 broken').click();
  await button('确认停用 broken').click();
  await button('启用 broken').waitFor();
  await button('启用 docs').click();
  await button('停用 docs').waitFor();
  await button('技能').click();
  await dialog.getByText('/docs:check', { exact: true }).waitFor();
  assert.deepEqual(errors, []);
});

test('运行中停用插件：本轮保留实时 MCP 并在下一轮生效（真实阻塞模型端到端）', async t => {
  const { url, browser, mockOpenAI } = await launchTestHost(
    t,
    async (write, dir, mockMCP) => {
      await write('config/plugins/docs/.aura-plugin/plugin.yaml',
        'name: docs\nversion: "2.1"\ndescription: 项目文档工具\n' +
        'mcp_servers:\n  - id: plugin-docs\n    type: http\n    url: ' + mockMCP.url + '\n    startup_timeout_seconds: 5\n');
      await write('config/plugins/docs/skills/check/SKILL.md', '---\nname: check\ndescription: 检查项目文档\n---\nCHECK_BODY');
    },
    { mcp: true, model: true },
  );

  const page = await browser.newPage({ viewport: { width: 1280, height: 830 } });
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(url);

  const button = name => page.getByRole('button', { name, exact: true });
  const input = page.getByRole('textbox', { name: '消息', exact: true });
  const dialog = page.getByRole('dialog', { name: '扩展中心' });

  // 第 1 轮启动并阻塞在真实模型调用阶段（已真实连接 plugin-docs MCP）。
  const turn1Entered = mockOpenAI.holdNextTurn();
  await input.fill('第一轮真实运行');
  await input.press('Enter');
  await turn1Entered;

  // 打开扩展中心 -> MCP，真实看到本轮可用 2 项。
  await button('扩展中心').click();
  await button('MCP').click();
  await dialog.getByText('plugin-docs', { exact: true }).waitFor();
  await dialog.getByText('本轮可用 2 项', { exact: true }).waitFor();

  // 运行期间停用 docs 插件：确认区提示「本轮继续使用，下一轮生效」。
  await button('插件').click();
  await button('停用 docs').click();
  await dialog.locator('.ext-confirm-warn').getByText(/本轮继续使用，下一轮生效/).waitFor();
  await button('确认停用 docs').click();
  await dialog.getByText('已停用', { exact: true }).waitFor();

  // 切回 MCP 页（P2-01 真实端到端）：仍展示 plugin-docs 及其本轮可用工具，并标注「本轮可用，下一轮停用」。
  await button('MCP').click();
  await dialog.getByText('plugin-docs', { exact: true }).waitFor();
  await dialog.getByText('本轮可用 2 项', { exact: true }).waitFor();
  await dialog.getByText('本轮可用，下一轮停用', { exact: true }).waitFor();

  // 释放第 1 轮模型，等待第 1 轮完成，再提交第 2 轮。
  await button('关闭扩展中心').click();
  mockOpenAI.releaseTurn();
  await page.locator('#timeline').getByText('mock reply #1').waitFor();

  await input.fill('第二轮验证停用生效');
  await input.press('Enter');
  await page.locator('#timeline').getByText('mock reply #2').waitFor();

  // 断言真实模型收到的工具清单：第 1 轮包含 plugin-docs 工具，第 2 轮不再包含。
  const reqs = mockOpenAI.getRequests();
  assert.equal(reqs.length, 2);
  const turn1Tools = (reqs[0].tools || []).map(x => x.function?.name);
  const turn2Tools = (reqs[1].tools || []).map(x => x.function?.name);
  assert.ok(turn1Tools.includes('mcp__plugin-docs__search_docs'), `turn1 missing plugin tool: ${turn1Tools}`);
  assert.ok(!turn2Tools.includes('mcp__plugin-docs__search_docs'), `turn2 should not have disabled plugin tool: ${turn2Tools}`);
  assert.deepEqual(errors, []);
});

test('首次粘贴技能与其他客户端启停后的草稿校验', async t => {
  const { url, browser } = await launchTestHost(t, async put => {
    await put('config/plugins/docs/.aura-plugin/plugin.yaml', 'name: docs\n');
    await put('config/plugins/docs/skills/check/SKILL.md', '---\ndescription: 检查文档\n---\nCHECK_BODY');
  });
  const page = await browser.newPage({ serviceWorkers: 'block' });
  page.setDefaultTimeout(6000);
  await page.goto(url);
  const input = page.getByRole('textbox', { name: '消息', exact: true });
  const warning = page.locator('#composerSkillNotice');
  const send = page.getByRole('button', { name: '发送消息', exact: true });
  const loaded = page.waitForResponse(r => r.url() === url + '/api/v1/extensions' && r.status() === 200);
  await input.fill('/skill:docs:check 请检查');
  assert.equal(await warning.isVisible(), false);
  await loaded;
  assert.equal(await warning.isVisible(), false);
  await input.fill('/skill:missing 请检查');
  await warning.getByText(/missing/).waitFor();
  const draft = '/docs:check 请检查';
  await input.fill(draft);
  await warning.waitFor({ state: 'hidden' });

  // 另一客户端刚停用插件，直接发送也必须在创建会话前发现失效。
  await setDocsEnabled(url, false);
  await send.click();
  await warning.getByText(/docs:check/).waitFor();
  assert.equal(await input.inputValue(), draft);
  assert.equal((await (await fetch(url + '/api/v1/conversations')).json()).conversations.length, 0);

  // 草稿没有继续编辑时也应感知恢复，随后能正常发送。
  await setDocsEnabled(url, true);
  await warning.waitFor({ state: 'hidden' });
  await send.click();
  await page.locator('#timeline').getByText(draft, { exact: true }).waitFor();
  const { conversations } = await (await fetch(url + '/api/v1/conversations')).json();
  const snap = await (await fetch(url + '/api/v1/conversations/' + conversations[0].id)).json();
  assert.match(snap.items.find(i => i.message?.role === 'user').message.input_context, /CHECK_BODY/);
});

test('Magpie 一键连接与刷新，保持星系、当前模型和其他来源', async t => {
  let models = ['vendor/a', 'vendor/b'];
  const gateway = http.createServer((req, res) => {
    res.setHeader('content-type','application/json');
    if (req.url === '/api/hello') return res.end(JSON.stringify({name:'magpie',version:'1.2.3'}));
    if (req.url === '/v1/models' && req.headers.authorization === 'Bearer magpie-aura') {
      return res.end(JSON.stringify({ data: models.map(id => ({id})) }));
    }
    res.writeHead(404).end();
  }).listen(0,'127.0.0.1');
  await once(gateway,'listening');
  t.after(() => gateway.close());
  const {url,browser} = await launchTestHost(t, async put => {
    await put('magpie/settings.json', JSON.stringify({port:gateway.address().port}));
  });
  const page = await browser.newPage({viewport:{width:1280,height:840}});
  page.setDefaultTimeout(4500);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  const getHub = async () => (await fetch(url+'/api/v1/models/hub')).json();
  const saved = await fetch(url+'/api/v1/models/providers/original', {
    method:'PUT',body:JSON.stringify({preset_id:'custom', name:'保留来源', base_url:'http://127.0.0.1:3333/v1', models:['first','second']})
  });
  assert.equal(saved.status,200);
  const before = await getHub();
  await page.goto(url);
  await page.locator('#openSettings').click();
  const dialog = page.locator('#modelHubDialog');
  const tabs = dialog.locator('[data-tab="providers"]');
  await tabs.click();
  const panel = dialog.getByRole('region',{name:'Magpie 网关'});
  await panel.getByText('已连接 · 2 个模型').waitFor();
  assert.equal(await panel.getByRole('button',{name:/停止/}).count(),0);
  const after = await getHub();
  assert.deepEqual(after.active,before.active);
  assert.deepEqual(after.presets,before.presets);
  assert.deepEqual(after.providers.find(p=>p.id==='original'),before.providers[0]);
  const options = panel.locator('[data-model]');
  const names = () => options.evaluateAll(rows=>rows.map(row=>row.dataset.model));
  const refresh = async () => {
    await panel.getByRole('button',{name:'管理 Magpie'}).click();
    await panel.getByRole('button',{name:'刷新模型'}).click();
  };
  assert.deepEqual(await names(),models);
  const search = panel.getByRole('searchbox');
  await search.fill('VENDOR/B');
  assert.deepEqual(await names(),['vendor/b']);
  await search.fill('');
  models = ['vendor/b','vendor/c','vendor/d'];
  await refresh();
  await panel.getByText('已连接 · 3 个模型').waitFor();
  assert.deepEqual(await names(),models);
  assert.equal((await getHub()).providers.length,2);
  models = [];
  await refresh();
  await panel.getByText('暂无可用模型').waitFor();
  assert.equal(await options.count(),0);
  assert.equal((await getHub()).providers.find(p=>p.preset_id==='magpie').models.length,3);
  await dialog.locator('[data-tab="galaxy"]').click();
  await dialog.locator('#hubGalaxyViewport').waitFor();
  await tabs.click();
  await dialog.getByRole('button',{name:/保留来源/}).click();
  await dialog.getByRole('button',{name:'second',exact:true}).waitFor();
  assert.deepEqual(errors,[]);
});

test('Magpie 手机搜索和选用仅更新当前对话，保留输入焦点与草稿', async t => {
  const gateway = http.createServer((req,res) => {
    res.setHeader('content-type','application/json');
    if (req.url === '/api/hello') return res.end('{"name":"magpie","version":"fixture"}');
    if (req.url === '/v1/models') return res.end('{"data":[{"id":"codex/gpt-5-astra"},{"id":"vendor/other"}]}');
    res.writeHead(404).end();
  }).listen(0,'127.0.0.1');
  await once(gateway,'listening');
  t.after(()=>gateway.close());
  const {url,browser} = await launchTestHost(t, async put => {
    await put('magpie/settings.json',JSON.stringify({port:gateway.address().port}));
  });
  const api = url+'/api/v1/';
  for (const title of ['对话甲','对话乙']) {
    const response = await fetch(api+'conversations',{method:'POST',body:JSON.stringify({title})});
    assert.ok(response.ok);
  }
  const active = async () => (await (await fetch(api+'models/hub')).json()).active;
  const before = await active();
  const page = await browser.newPage({viewport:{width:375,height:812},isMobile:true,hasTouch:true});
  page.setDefaultTimeout(7500);
  await page.goto(url);
  const prompt = page.locator('#promptInput');
  await prompt.fill('继续输入');
  const title = await page.locator('#crumb').textContent();
  await page.locator('#composeModelBtn').getByText('演示模式',{exact:true}).waitFor();
  await page.locator('#openSettings').tap();
  const dialog = page.locator('#modelHubDialog');
  await dialog.getByRole('tab',{name:'模型来源'}).tap();
  await dialog.getByText('已连接 · 2 个模型').waitFor();
  assert.equal(await dialog.getByLabel('应用范围').inputValue(),'chat');
  await dialog.getByRole('searchbox').fill('GPT-5 Astra');
  const model = dialog.getByRole('button',{name:'GPT-5 Astra',exact:true});
  assert.ok(await model.evaluate(el=>el.getBoundingClientRect().right<=visualViewport.width+1));
  await model.tap();
  await dialog.waitFor({state:'hidden'});
  await page.locator('#composeModelBtn').getByText('GPT-5 Astra',{exact:true}).waitFor();
  assert.equal(await prompt.inputValue(),'继续输入');
  assert.ok(await prompt.evaluate(el=>document.activeElement===el));
  await page.keyboard.type(' ok');
  assert.equal(await prompt.inputValue(),'继续输入 ok');
  const {conversations} = await (await fetch(api+'conversations')).json();
  assert.equal(conversations.length,2);
  assert.deepEqual(conversations.find(c=>c.title===title).model_target,{provider_id:'magpie-local',model:'codex/gpt-5-astra'});
  assert.ok(!conversations.find(c=>c.title!==title).model_target);
  assert.deepEqual(await active(),before);
});

test('真实本机 Magpie 复用和目录比对', {skip: !process.env.AURA_REAL_MAGPIE_PORT}, async t => {
  const port=Number(process.env.AURA_REAL_MAGPIE_PORT);
  const gateway=`http://127.0.0.1:${port}`;
  async function catalog() {
    const hello = await (await fetch(gateway+'/api/hello',{redirect:'error'})).json();
    assert.equal(hello.name,'magpie');
    const res = await fetch(gateway+'/v1/models',{headers:{authorization:'Bearer magpie-aura'},redirect:'error'});
    assert.equal(res.status,200);
    return [...new Set((await res.json()).data.map(m=>m.id))].sort();
  }
  const expected=await catalog();
  assert.ok(expected.length);
  const {url,browser}=await launchTestHost(t, async put=>{
    await put('magpie/settings.json',JSON.stringify({port}));
  });
  const page=await browser.newPage({viewport:{width:1250,height:850}});
  page.setDefaultTimeout(7500);
  await page.goto(url);
  await page.locator('#openSettings').click();
  await page.locator('#modelHubDialog [data-tab="providers"]').click();
  const panel=page.getByRole('region',{name:'Magpie 网关'});
  await panel.getByText('已连接 · '+expected.length+' 个模型').waitFor();
  const actual=await panel.locator('[data-model]').evaluateAll(rows=>rows.map(row=>row.dataset.model));
  assert.deepEqual(actual.sort(),expected);
  const status=await (await fetch(url+'/api/v1/models/magpie')).json();
  assert.equal(status.managed,false);
  assert.equal(status.online,true);
  assert.equal((await fetch(url+'/api/v1/models/magpie',{method:'DELETE'})).status,409);
  assert.deepEqual(await catalog(),expected);
  t.diagnostic(`Magpie ${status.version}, ${actual.length} models matched, external instance retained`);
});

test('发行包按需启动与手动停止内置 Magpie', {skip: !process.env.AURA_TEST_BUNDLE}, async t => {
  const listener = createServer().listen(0,'127.0.0.1');
  await once(listener,'listening');
  const port = listener.address().port;
  await new Promise(resolve=>listener.close(resolve));
  const {url,browser}=await launchTestHost(t, async put=>{
    await put('magpie/settings.json', JSON.stringify({port}));
  });
  const page=await browser.newPage({viewport:{width:390,height:844},isMobile:true,hasTouch:true});
  page.setDefaultTimeout(16000);
  await page.goto(url);
  await page.getByRole('button',{name:'使用 Magpie',exact:true}).tap();
  const panel=page.getByRole('region',{name:'Magpie 网关'});
  await panel.getByText('暂无可用模型').waitFor();
  await panel.getByRole('button',{name:'管理 Magpie'}).tap();
  assert.ok(await panel.evaluate(el=>el.getBoundingClientRect().right<=visualViewport.width+1));
  assert.equal((await (await fetch(url+'/api/v1/models/magpie')).json()).managed,true);
  await panel.getByRole('button',{name:'停止内置网关'}).tap();
  await panel.getByText('已停止',{exact:true}).waitFor();
  await page.reload();
  await page.getByRole('button',{name:'使用 Magpie',exact:true}).tap();
  await panel.getByText('已停止',{exact:true}).waitFor();
  await assert.rejects(fetch(`http://127.0.0.1:${port}/api/hello`));
});

test('发行包从 Aura 发送消息，经真实 Magpie 转发到本地模拟模型', {skip: !process.env.AURA_TEST_BUNDLE}, async t => {
  const mock = await startMockOpenAIServer();
  t.after(() => mock.server.close());
  const listener = createServer().listen(0,'127.0.0.1');
  await once(listener,'listening');
  const port = listener.address().port;
  await new Promise(resolve=>listener.close(resolve));
  const binary = path.join(path.dirname(process.env.AURA_TEST_BINARY),'libexec','magpie');
  const {url,browser}=await launchTestHost(t, async (put,dir)=>{
    await put('magpie/settings.json',JSON.stringify({port}));
    execFileSync(binary,['provider','add','aura-fixture','url='+mock.url,'key=local-test','models=aura-example'],{
      cwd:dir, timeout:15000,
      env:{PATH:process.env.PATH,HOME:dir,XDG_CONFIG_HOME:dir,XDG_CACHE_HOME:dir,MAGPIE_NO_STATS:'1',MAGPIE_NO_INSTALL:'1',MAGPIE_ADDR:'127.0.0.1:'+port},
    });
  });
  const page=await browser.newPage();
  page.setDefaultTimeout(15000);
  await page.goto(url);
  await page.locator('#promptInput').fill('verify magpie routing');
  await page.getByRole('button',{name:'使用 Magpie',exact:true}).click();
  const panel=page.getByRole('region',{name:'Magpie 网关'});
  await panel.getByRole('button',{name:'aura-example',exact:true}).click();
  await page.locator('#modelHubDialog').waitFor({state:'hidden'});
  assert.equal(await page.locator('#promptInput').inputValue(),'verify magpie routing');
  await page.locator('#promptInput').press('Enter');
  await page.locator('#timeline').getByText(/mock reply #/).last().waitFor();
  const chats=mock.getRequests().filter(r=>r.messages?.some(m=>m.content==='verify magpie routing'));
  assert.ok(chats.some(r=>r.model==='aura-example' && r.stream===true));
});

test('Magpie 订阅授权取消、重试与同步', async t => {
  let authorized = false;
  const gateway = http.createServer((req,res)=>{
    res.setHeader('content-type','application/json');
    if (req.url === '/api/hello') return res.end('{"name":"magpie","version":"fixture"}');
    if (req.url === '/v1/models') return res.end(authorized ? '{"data":[{"id":"subscription/reviewer"}]}' : '{"data":[]}');
    res.writeHead(404).end();
  }).listen(0,'127.0.0.1');
  await once(gateway,'listening');
  t.after(()=>gateway.close());
  const {url,browser} = await launchTestHost(t, async (put,dir) => {
    await put('magpie/settings.json', JSON.stringify({port:gateway.address().port}));
    await put('libexec/magpie',`#!/bin/sh
echo example-private-callback
case "$*" in
  "accounts add claude") read consent && test "$consent" = "yes" ;;
  "accounts add codex") exec sleep 60 ;;
  *) exit 1 ;;
esac
`);
    await chmod(path.join(dir,'libexec/magpie'),0o700);
  },{loginFixture:true});
  const getHub = async () => (await fetch(url+'/api/v1/models/hub')).json();
  const page = await browser.newPage({viewport:{width:390,height:844},hasTouch:true});
  page.setDefaultTimeout(8000);
  await page.goto(url);
  await page.locator('#openSettings').tap();
  await page.locator('#modelHubDialog [data-tab="providers"]').tap();
  await page.getByText('暂无可用模型').waitFor();
  const login = page.getByRole('button',{name:'登录 Claude'});
  assert.equal(await page.getByRole('button',{name:/继续登录/}).count(),0);
  const codexRequest = page.waitForRequest('**/api/v1/models/magpie/login/codex');
  await page.getByRole('button',{name:'登录 ChatGPT'}).tap();
  await codexRequest;
  await page.getByRole('button',{name:'取消授权'}).tap();
  await page.getByText(/已停止等待/).waitFor();
  const response = page.waitForResponse('**/api/v1/models/magpie/login/claude');
  await login.tap();
  await page.getByText(/账号可能被限制/).waitFor();
  authorized = true;
  await page.getByRole('button',{name:/继续登录/}).tap();
  await page.getByText(/登录成功/).waitFor();
  assert.deepEqual(await (await response).json(),{authorized:true});
  await page.getByText(/已连接 · 1 个模型/).waitFor();
  assert.ok((await getHub()).providers.some(p=>p.models.includes('subscription/reviewer')));
  assert.equal(await page.getByText('example-private-callback').count(),0);
});

test('Magpie 独立开发、评审来源和单端恢复默认', async t => {
  const listener = http.createServer((req,res)=>res.writeHead(404).end()).listen(0,'127.0.0.1');
  await once(listener,'listening');
  t.after(()=>listener.close());
  const {url,browser} = await launchTestHost(t, async put => {
    await put('magpie/settings.json',JSON.stringify({port:listener.address().port}));
  });
  for (const [id, preset, models] of [['dev','custom',['edit','next']], ['review','magpie',['vendor/check:1']]]) {
    const saved = await fetch(url+'/api/v1/models/providers/'+id, {
      method:'PUT',body:JSON.stringify({preset_id:preset, name:id, base_url:'http://127.0.0.1:3333/v1', models})
    });
    assert.equal(saved.status,200);
  }
  const getHub = async () => (await fetch(url+'/api/v1/models/hub')).json();
  const before = await getHub();
  const page = await browser.newPage({viewport:{width:390,height:844},hasTouch:true});
  page.setDefaultTimeout(8000);
  const open = async () => {
    await page.goto(url);
    await page.locator('#openSettings').tap();
    await page.locator('#modelHubDialog [data-tab="providers"]').tap();
    await page.getByLabel('切换模型来源').selectOption({label:'开发与评审模型'});
  };
  await open();
  const codex = page.getByLabel('Codex 开发',{exact:true});
  const claude = page.getByLabel('Claude Code 评审',{exact:true});
  const save = page.getByRole('button',{name:'保存协作配置'});
  assert.equal(await claude.locator('option').count(),2);
  assert.equal(await codex.locator('option').count(),4);
  await codex.selectOption({label:'dev · next'});
  await claude.selectOption({label:'review · vendor/check:1'});
  await save.tap();
  await page.getByText(/已保存，下次运行/).waitFor();
  await open();
  assert.equal(await codex.locator('option:checked').textContent(),'dev · next');
  assert.equal(await claude.locator('option:checked').textContent(),'review · vendor/check:1');
  await codex.selectOption('');
  await save.tap();
  await page.getByText(/已保存，下次运行/).waitFor();
  const after = await getHub();
  assert.deepEqual(after.active,before.active);
  assert.deepEqual(after.providers,before.providers);
  assert.deepEqual(after.development.claude,{provider_id:'review',model:'vendor/check:1'});
  assert.equal(after.development.codex.provider_id,'');
});
