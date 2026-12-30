import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, mkdir, rm, writeFile, readFile } from 'node:fs/promises';
import { createServer } from 'node:net';
import { createServer as createModelServer } from 'node:http';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { chromium, webkit } from 'playwright';

const turnTitle = '核对两个并行读取';
const failureTitle = '检查缺失文件';
const longOutput = '第一项的输出 <script>literal</script>\n' + '可选择的长结果\n'.repeat(180);
const root = fileURLToPath(new URL('../../', import.meta.url));
const baseTime = 1780000000000;

async function seedHistory(dir) {
  const folder = path.join(dir, '.aura/conversations/conv_test');
  await mkdir(folder, { recursive: true });
  async function stream(name, values) {
    const lines = values.map((payload, i) => JSON.stringify({ ordinal: i + 1, updated_at: baseTime + i, payload }));
    await writeFile(path.join(folder, name + '.jsonl'), lines.join('\n') + '\n');
  }
  await stream('metadata', [{ id: 'conv_test', root_session_id: 'sess_test', title: '回看验收', created_at: baseTime }]);
  const items = [];
  function item(turn, kind, body) {
    items.push({ id: 'item_' + items.length, turn_id: turn, kind, created_at: baseTime + items.length * 100, [kind]: body });
  }
  item('', 'message', { role: 'assistant', text: '早期记录' });
  item('turn_one', 'message', { role: 'user', text: turnTitle + '\n请保留第二行。' });
  for (let i = 0; i < 48; i++) item('turn_one', 'message', { role: 'assistant', text: '步骤 ' + i });
  item('turn_one', 'tool_call', { name: 'read_alpha', call_id: 'shared', arguments: { path: 'alpha.txt' } });
  item('turn_one', 'tool_call', { name: 'read_beta', call_id: 'beta', arguments: { path: 'beta.txt' } });
  item('turn_one', 'tool_result', { name: 'read_beta', call_id: 'beta', output: '第二项先完成' });
  item('turn_one', 'tool_result', { name: 'read_alpha', call_id: 'shared', output: longOutput });
  item('turn_two', 'message', { role: 'user', text: failureTitle });
  item('turn_two', 'tool_call', { name: 'read_alpha', call_id: 'shared', arguments: { path: 'missing.txt' } });
  item('turn_two', 'tool_result', { name: 'read_alpha', call_id: 'shared', output: 'ENOENT: missing.txt', is_error: true });
  item('turn_two', 'error', { message: '读取失败' });
  item('turn_three', 'message', { role: 'user', text: '中断恢复' });
  item('turn_three', 'tool_call', { name: 'pending_tool', call_id: 'pending', arguments: {} });
  await stream('sess_test', items);
  await stream('sess_test_turns', [
    { turn_id: 'turn_one', harness_id: 'codex', provider_name: 'Magpie', model: 'codex/gpt-6.3-astra', status: 'completed', started_at: baseTime, first_token_at: baseTime + 250, updated_at: baseTime + 5500 },
    { turn_id: 'turn_two', status: 'failed', started_at: baseTime + 5400, updated_at: baseTime + 5900, error: '读取失败' },
    { turn_id: 'turn_three', status: 'running', started_at: baseTime + 5900, updated_at: baseTime + 5900 },
  ]);
}

test('在真实 Runtime 中按轮回看、重连并恢复阅读位置', async (t) => {
  const dir = await mkdtemp(path.join(tmpdir(), 'aura-trajectory-test-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  await seedHistory(dir);
  const binary = process.env.AURA_TEST_BINARY || path.join(dir, 'aura');
  if (!process.env.AURA_TEST_BINARY) execFileSync('go', ['build', '-o', binary, './cmd/aura'], { cwd: root });
  const probe = createServer().listen(0, '127.0.0.1');
  await once(probe, 'listening');
  const addr = '127.0.0.1:' + probe.address().port;
  await new Promise(resolve => probe.close(resolve));
  const url = 'http://' + addr;
  let server;
  async function start() {
    server = spawn(binary, ['serve', '--addr', addr, '--no-local-auth'], {
      cwd: dir, env: { ...process.env, HOME: dir, XDG_CONFIG_HOME: dir, AURA_API_KEY: '' }, stdio: 'ignore',
    });
    for (let i = 0; i < 100; i++) {
      if (server.exitCode !== null) throw Error('Runtime exited: ' + server.exitCode);
      const response = await fetch(url + '/api/v1/conversations').catch(() => null);
      if (response?.ok && (await response.json()).conversations?.length) return;
      await delay(50);
    }
    throw Error('Runtime did not restore fixture');
  }
  async function stop() {
    if (server && server.exitCode === null && server.signalCode === null) {
      const done = once(server, 'exit');
      server.kill('SIGTERM');
      await done;
    }
  }
  t.after(stop);
  await start();
  const browser = process.env.AURA_BROWSER === 'webkit'
    ? await webkit.launch()
    : await chromium.launch({ executablePath: process.env.AURA_CHROMIUM_PATH });
  t.after(() => browser.close());
  await t.test('历史回复显示当轮引擎和模型，切换和刷新不改写来源', async t => {
    const page = await browser.newPage({viewport:{width:390,height:844},hasTouch:true});
    t.after(()=>page.close());
    page.setDefaultTimeout(4500);
    const branch = await (await page.request.post(url+'/api/v1/conversations/conv_test/branches',{data:{through_turn_id:'turn_one'}})).json();
    t.after(()=>fetch(url+'/api/v1/conversations/'+branch.id,{method:'DELETE'}));
    await page.goto(url);
    await page.waitForFunction(id => sessionStorage.getItem('aura.selected')===id,branch.id);
    const msg = page.locator('#chat-turn-turn_one .msg.assistant').last();
    await msg.waitFor();
    const label = () => msg.evaluate(el => getComputedStyle(el,'::before').content);
    assert.match(await label(),/Codex · 选用 codex\/gpt-6.3-astra · Magpie/);
    await page.locator('#promptInput').fill('新一轮使用内置引擎');
    await page.locator('#sendBtn').tap();
    const latest = page.locator('#timeline .msg.assistant').filter({hasText:'Aura Demo'}).last();
    await latest.waitFor();
    await page.reload();
    await latest.waitFor();
    assert.match(await label(),/Codex · 选用 codex\/gpt-6.3-astra · Magpie/);
    assert.match(await latest.evaluate(el=>getComputedStyle(el,'::before').content),/Aura/);
  });
  for (const width of [390,1280]) await t.test(width + 'px 压缩后重启续聊，回退恢复提问与附件并可重新发送', async t => {
    const page = await browser.newPage({viewport:{width,height:850}});
    t.after(() => page.close());
    page.setDefaultTimeout(5000);
    const collection = url + '/api/v1/conversations';
    const title = '上下文验收 ' + width;
    const original = await (await fetch(collection,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({title})})).json();
    const endpoint = collection + '/' + original.id;
    const snapshot = async address => (await fetch(address)).json();
    await page.goto(url);
    if (width < 500) await page.locator('#sidebar').click();
    await page.locator('#history button').filter({hasText:title}).click();
    const prompt = page.getByRole('textbox',{name:'消息',exact:true});
    await page.locator('#attachmentPicker').setInputFiles({name:'目标.txt',mimeType:'text/plain',buffer:Buffer.from('保留这份附件')});
    await prompt.fill('第一轮保留设计目标');
    await prompt.press('Enter');
    const rewind = page.getByRole('button',{name:'回退并编辑本轮',exact:true});
    await rewind.waitFor();
    assert.match(await page.locator('#contextUsage').innerText(),/32,?768/);
    await page.getByRole('button',{name:'压缩上下文',exact:true}).click();
    await page.getByText('上下文摘要',{exact:true}).first().click();
    await page.locator('#timeline').getByText(/Demo 历史摘录/).first().waitFor();
    const compacted = await snapshot(endpoint);
    assert.equal(compacted.items.filter(i => i.kind === 'context_summary').length,1);
    assert.equal(compacted.items[0].message.text,'第一轮保留设计目标');
    assert.equal((await fetch(endpoint+'/compact',{method:'POST'})).status,409);
    await stop(); await start();
    await page.reload();
    if (width < 500) await page.locator('#sidebar').click();
    await page.locator('#history button').filter({hasText:title}).click();
    await prompt.fill('第二轮继续');
    await prompt.press('Enter');
    await rewind.nth(1).waitFor();
    await rewind.first().click();
    await page.waitForFunction(() => document.querySelector('#promptInput').value === '第一轮保留设计目标');
    assert.equal(await prompt.evaluate(el=>el === document.activeElement),true);
    await page.locator('#attachmentDraft').getByText('目标.txt',{exact:true}).waitFor();
    assert.equal(await page.locator('#timeline .msg').count(),0);
    await prompt.fill('修改后的目标');
    await prompt.press('Enter');
    await rewind.waitFor();
    const list = await snapshot(collection);
    const branch = list.conversations.find(c=>c.branched_from === original.id);
    assert.ok(branch);
    const forked = await snapshot(collection+'/'+branch.id);
    assert.equal(forked.turns.length,1);
    assert.equal(forked.items[0].message.text,'修改后的目标');
    const file = forked.items[0].message.attachments[0];
    assert.equal(await (await fetch(collection+'/'+branch.id+'/attachments/'+file.id)).text(),'保留这份附件');
    assert.equal((await snapshot(endpoint)).turns.length,3);
  });
  await t.test('思考强度按轮发送，刷新保留选择并可恢复默认', async t => {
    const model = createModelServer((_req,res) => {
      res.setHeader('Content-Type','application/json');
      res.end(JSON.stringify({choices:[{message:{role:'assistant',content:'OK'}}]}));
    }).listen(0,'127.0.0.1');
    await once(model,'listening');
    t.after(() => new Promise(resolve => model.close(resolve)));
    const modelsAPI = url + '/api/v1/models/';
    async function put(path, body) {
      const res = await fetch(modelsAPI + path, {method:'PUT', headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
      assert.equal(res.ok,true,await res.text());
    }
    await put('providers/effort-test',{preset_id:'custom',name:'测试模型', protocol:'openai',
      base_url:'http://127.0.0.1:'+model.address().port,api_key:'fixture',models:['gpt-6.2-astra','kimi-k3.1-pro'],input_limits:{'kimi-k3.1-pro':4096},default_model:'gpt-6.2-astra',enabled:true});
    t.after(async () => {
      await put('active',{mode:'startup'});
      await fetch(modelsAPI + 'providers/effort-test',{method:'DELETE'});
    });
    for (const width of [390, 1440]) {
      const kimi = width === 390;
      await put('active',{mode:'provider',provider_id:'effort-test',model:kimi ? 'kimi-k3.1-pro' : 'gpt-6.2-astra'});
      const page = await browser.newPage({ viewport: { width, height: 850 } });
      t.after(() => page.close());
      page.setDefaultTimeout(3500);
      await page.goto(url);
      const trigger = page.getByTitle('选择思考强度', { exact: true });
      const slider = page.getByRole('slider', { name: '思考强度' });
      await trigger.click();
      await slider.press('Home');
      assert.equal(await slider.getAttribute('max'), kimi ? '2' : '4');
      await slider.press('ArrowRight');
      if (!kimi) await slider.press('ArrowRight');
      assert.equal(await slider.getAttribute('aria-valuetext'), '高');
      const bounds = await slider.boundingBox();
      assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= width);
      await page.mouse.click(bounds.x + bounds.width - 3, bounds.y + bounds.height / 2);
      assert.equal(await slider.getAttribute('aria-valuetext'), '最高');
      await slider.press('Escape');
      assert.equal(await trigger.evaluate(el => el === document.activeElement), true);
      await page.reload();
      await page.getByRole('button', { name: '最高', exact: true }).waitFor();
      async function send(expected) {
        await page.getByRole('textbox', { name: '消息' }).fill('验证思考强度');
        const accepted = page.waitForResponse(r => r.url().endsWith('/messages') && r.request().method() === 'POST');
        await page.getByRole('button', { name: '发送消息', exact: true }).click();
        const response = await accepted;
        assert.ok(response.ok());
        assert.equal(response.request().postDataJSON().reasoning_effort, expected);
      }
      await send('max');
      await page.waitForFunction(limit => document.querySelector('#contextUsage').textContent.endsWith(limit + ' token'), kimi ? '4,096' : '32,768');
      await trigger.click();
      await page.getByRole('button', { name: '恢复模型默认强度' }).click();
      await slider.press('Escape');
      await send('');
      await page.close();
    }
  });
  for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 720 }]) {
    await t.test(String(viewport.width) + 'px', async (t) => {
      const context = await browser.newContext({ viewport, hasTouch: viewport.width < 500 });
      t.after(() => context.close());
      const page = await context.newPage();
      page.setDefaultTimeout(6000);
      const errors = [];
      page.on('pageerror', e => errors.push(e.message));
      await page.goto(url);
      const pane = page.locator('#runsPane');
      const detail = pane.locator('#runStep');
      const button = name => pane.getByRole('button', { name });
      async function selectFixture() {
        const fixture = page.locator('#history button').filter({ hasText: '回看验收' });
        await fixture.waitFor({ state: 'attached' });
        if (viewport.width < 500) await page.locator('#sidebar').click();
        await fixture.click();
        await page.waitForFunction(() => document.querySelector('#statusPill').textContent === '空闲');
      }
      async function openRuns() {
        await page.locator('#tabRuns').click();
        await button(new RegExp(turnTitle)).waitFor();
      }
      await selectFixture();
      await openRuns();
      await button(/历史记录/).click();
      await button(/助手/).click();
      await detail.getByText('早期记录', { exact: true }).waitFor();
      await button('返回步骤').click();
      await button('返回轮次').click();
      await button(/中断恢复.*已中断/).click();
      await button(/pending_tool.*结果未知/).click();
      await detail.getByText(/side-effect outcome is unknown/).waitFor();
      await button('返回步骤').click();
      await button('返回轮次').click();
      await button(new RegExp(failureTitle + '.*失败')).click();
      await button(/read_alpha.*失败/).click();
      await detail.getByText('ENOENT: missing.txt', { exact: true }).waitFor();
      await button('返回步骤').click();
      await button(/错误.*读取失败/).click();
      await detail.getByText('读取失败', { exact: true }).last().waitFor();
      await button('返回步骤').click();
      await button('返回轮次').click();
      const firstTurn = button(new RegExp(turnTitle));
      assert.match(await firstTurn.innerText(), /首字 250ms · 总计 5.5s/);
      await firstTurn.focus();
      await page.keyboard.press('Enter');
      assert.equal(await button(/助手/).count(), 48);
      await button(/read_beta/).click();
      await detail.getByText('第二项先完成', { exact: true }).waitFor();
      await button('返回步骤').click();
      const alpha = button(/read_alpha/);
      await alpha.scrollIntoViewIfNeeded();
      const listTop = await pane.evaluate(el => el.scrollTop);
      await alpha.click();
      assert.match(await pane.innerText(), /alpha\.txt/);
      await detail.getByText('300ms', { exact: true }).waitFor();
      const output = pane.locator('pre').filter({ hasText: '第一项的输出' });
      assert.equal(await output.textContent(), longOutput);
      assert.equal(await pane.evaluate(el => el.scrollWidth <= el.clientWidth + 1), true);
      await pane.hover();
      await page.mouse.wheel(0, 540);
      await page.waitForFunction(() => document.querySelector('#runsPane').scrollTop > 100);
      // WebKit 在滚轮事件后可能继续惯性滚动，停稳再记录重连前的位置。
      await pane.evaluate(el => new Promise(resolve => {
        let last = el.scrollTop, stable = 0;
        function measure() {
          stable = last === el.scrollTop ? stable + 1 : 0;
          last = el.scrollTop;
          if (stable >= 5) resolve();
          else requestAnimationFrame(measure);
        }
        requestAnimationFrame(measure);
      }));
      await output.evaluate(el => {
        const range = document.createRange();
        range.setStart(el.firstChild, 0);
        range.setEnd(el.firstChild, 6);
        getSelection().removeAllRanges();
        getSelection().addRange(range);
      });
      const readingTop = await pane.evaluate(el => el.scrollTop);
      const actions = page.locator('#timeline').getByRole('group', { name: '本轮操作' });
      const previousCount = await actions.count();
      const msg = '实时运行 ' + viewport.width;
      const response = await page.request.post(url + '/api/v1/conversations/conv_test/messages', { data: { text: msg, mode: 'normal' } });
      assert.equal(response.ok(), true, await response.text());
      await page.waitForFunction(s => document.querySelector('#timeline')?.textContent.includes(s), msg);
      await page.waitForFunction(() => document.querySelector('#statusPill').textContent === '空闲');
      assert.equal(await actions.count(), previousCount + 1);
      const liveTime = await actions.last().locator('time').getAttribute('datetime');
      assert.ok(Date.parse(liveTime) > baseTime);
      assert.equal(await page.evaluate(() => String(getSelection())), longOutput.slice(0, 6));
      await stop();
      await page.waitForFunction(() => document.querySelector('#statusPill').textContent.includes('重新连接'));
      assert.equal(await page.locator('#sendBtn').isDisabled(), true);
      assert.equal(await page.locator('#connectionNotice').isVisible(), true);
      await start();
      await page.waitForFunction(() => document.querySelector('#statusPill').textContent === '空闲');
      assert.equal(await page.locator('#sendBtn').isEnabled(), true);
      assert.equal(await page.locator('#connectionNotice').isVisible(), false);
      assert.equal(await actions.count(), previousCount + 1);
      assert.equal(await actions.last().locator('time').getAttribute('datetime'), liveTime);
      assert.equal(await output.textContent(), longOutput);
      assert.equal(await page.evaluate(() => String(getSelection())), longOutput.slice(0, 6));
      assert.ok(Math.abs(await pane.evaluate(el => el.scrollTop) - readingTop) <= 2);
      await button('返回步骤').click();
      assert.equal(await alpha.evaluate(el => document.activeElement === el), true);
      assert.ok(Math.abs(await pane.evaluate(el => el.scrollTop) - listTop) <= 2);
      await button('返回轮次').click();
      await button(new RegExp(msg)).waitFor();
      await page.reload();
      await selectFixture();
      await openRuns();
      await button(new RegExp(msg)).click();
      await button(/助手/).waitFor();
      await page.locator('#tabChat').click();
      await page.getByRole('textbox', { name: '消息' }).fill('继续对话');
      if (viewport.width < 500) await page.locator('#sidebar').click();
      await page.locator('#new').click();
      await page.locator('#hubPaneEngines').getByRole('button', { name: '使用 Aura Native 新建对话' }).click();
      await page.locator('#modelHubDialog').waitFor({ state: 'hidden' });
      await page.locator('#tabRuns').click();
      await pane.getByText('暂无轮次记录', { exact: true }).waitFor();
      assert.equal(await button(new RegExp(turnTitle)).count(), 0);
      await page.locator('#tabChat').click();
      await selectFixture();
      await openRuns();
      assert.deepEqual(errors, []);
    });
  }
  await t.test('新建对话与原对话切换配置，重启后恢复并继续发送', async (t) => {
    const provider = { id: 'fixture', preset_id: 'kimi', name: '测试 Kimi', protocol: 'openai', base_url: url + '/v1',
      api_key: 'fixture-only', models: ['model-a', 'kimi-k3.1-pro'], default_model: 'model-a', enabled: true };
    const api = url + '/api/v1/';
    const saved = await fetch(api + 'models/providers/fixture', {
      method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(provider),
    });
    assert.equal(saved.ok, true, await saved.text());
    const context = await browser.newContext({ viewport: { width: 390, height: 780 } });
    t.after(() => context.close());
    const page = await context.newPage();
    await page.goto(url);
    await page.locator('#sidebar').click();
    await page.locator('#new').click();
    const pane = page.locator('#hubPaneEngines');
    await pane.getByRole('button', { name: /测试 Kimi/ }).click();
    await pane.getByRole('combobox', { name: '会话模型' }).selectOption('kimi-k3.1-pro');
    const aligned = await pane.evaluate(el => {
      const card = el.querySelector('.pair-sources [aria-pressed=true]').getBoundingClientRect();
      const wire = el.querySelector('.wire-line');
      const end = wire.getPointAtLength(wire.getTotalLength());
      const origin = wire.ownerSVGElement.getBoundingClientRect();
      return el.scrollWidth <= el.clientWidth + 1 && Math.abs(end.x + origin.left - card.left) < 4
        && Math.abs(end.y + origin.top - card.top - card.height / 2) < 2;
    });
    assert.ok(aligned);
    const created = page.waitForResponse(r => r.url() === api + 'conversations' && r.request().method() === 'POST');
    await pane.getByRole('button', { name: '使用 Aura Native 新建对话' }).click();
    const conv = await (await created).json();
    assert.deepEqual(conv.model_target, { provider_id: 'fixture', model: 'kimi-k3.1-pro' });
    await page.waitForFunction(() => document.querySelector('#composeModelBtn').textContent.includes('kimi-k3.1-pro'));
    await page.evaluate(() => localStorage.setItem('aura_reasoning_effort','medium'));
    await page.reload();
    await page.getByRole('button', { name: '高', exact:true }).waitFor();
    await page.getByTitle('选择思考强度', { exact: true }).click();
    const slider = page.getByRole('slider', { name: '思考强度' });
    await slider.press('Home');
    await slider.press('ArrowRight');
    assert.equal(await slider.getAttribute('max'), '2');
    assert.equal(await slider.getAttribute('aria-valuetext'), '高');
    await slider.press('ArrowRight');
    assert.equal(await slider.getAttribute('aria-valuetext'), '最高');
    assert.doesNotMatch(await page.locator('#effortPopover').innerText(), /实际使用/);
    await slider.press('Escape');
    await stop();
    await start();
    const { conversations } = await (await fetch(api + 'conversations')).json();
    assert.deepEqual(conversations.find(c => c.id === conv.id).model_target, conv.model_target);
    const hub = await (await fetch(api + 'models/hub')).json();
    assert.equal(hub.active.mode, 'startup');
    await page.reload();
    await page.locator('#composeModelBtn').click();
    await page.getByRole('dialog',{name:'切换模型'}).getByRole('button',{name:'执行引擎'}).click();
    const apply = pane.getByRole('button', {name:'应用到当前对话',exact:true});
    await apply.waitFor({timeout:3000});
    assert.equal(await pane.getByRole('combobox',{name:'会话模型'}).inputValue(),'kimi-k3.1-pro');
    await pane.getByRole('button',{name:/跟随模型星系/}).click();
    const change = page.waitForResponse(r => r.url() === api+'conversations/'+conv.id+'/execution' && r.request().method()==='PUT');
    await apply.click();
    assert.ok((await change).ok());
    await page.locator('#modelHubDialog').waitFor({state:'hidden'});
    const updated = (await (await fetch(api+'conversations')).json()).conversations;
    assert.equal(updated.length,conversations.length);
    assert.ok(!updated.find(c=>c.id===conv.id).model_target);
    await page.getByRole('textbox', {name:'消息'}).fill('继续原来的对话');
    const accepted = page.waitForResponse(r=>r.url()===api+'conversations/'+conv.id+'/messages');
    await page.locator('#sendBtn').click();
    assert.ok((await accepted).ok());
    await page.waitForFunction(() => document.querySelector('#statusPill').textContent==='空闲' && document.querySelector('#timeline').textContent.includes('继续原来的对话'));

    for (const [engine, model] of [['claude-code', 'kimi-k3.1-pro'], ['codex', 'unknown']]) {
      const invalid = await fetch(api + 'conversations', {method: 'POST', headers: {'Content-Type':'application/json'},
        body: JSON.stringify({harness_id: engine, model_target: {provider_id: 'fixture', model}})});
      assert.equal(invalid.ok, false);
    }
  });
  await t.test('会话菜单可置顶、分支、分享和删除独立会话', async t => {
    const context = await browser.newContext({ viewport: {width: 1280, height: 800} });
    t.after(() => context.close());
    const page = await context.newPage();
    page.setDefaultTimeout(7000);
    await page.goto(url);
    const source = page.locator('.history-row[data-id="conv_test"]');
    const more = source.getByRole('button', {name:'更多操作'});
    await more.focus();
    await page.keyboard.press('Enter');
    await page.getByRole('menuitem',{name:'重命名'}).waitFor();
    await page.keyboard.press('Escape');
    assert.equal(await more.evaluate(el => el === document.activeElement), true);
    async function action(row, name) {
      await row.getByRole('button',{name:'更多操作'}).click();
      await page.getByRole('menuitem',{name,exact:true}).click();
    }
    const modal = page.locator('#conversationAction');
    await action(source,'置顶');
    await page.waitForFunction(() => document.querySelector('#history > :first-child')?.dataset.id === 'conv_test');
    await source.locator('.hist').click({button:'right'});
    await page.getByRole('menuitem',{name:'重命名'}).click();
    await modal.getByRole('textbox').fill('分支验收源');
    await modal.getByRole('button',{name:'保存'}).click();
    await source.getByRole('button',{name:'分支验收源', exact:true}).waitFor();
    await stop();
    await start();
    await page.reload();
    await source.getByRole('button',{name:'分支验收源', exact:true}).waitFor();
    assert.equal(await page.locator('#history > :first-child').getAttribute('data-id'),'conv_test');
    await action(source,'创建聊天分支');
    await modal.getByRole('combobox').selectOption('turn_one');
    const response = page.waitForResponse(r=>r.url().endsWith('/conv_test/branches') && r.request().method()==='POST');
    await modal.getByRole('button',{name:'创建分支'}).click();
    const branch = await (await response).json();
    const row = page.locator('.history-row[data-id="'+branch.id+'"]');
    const branchURL = url+'/api/v1/conversations/'+branch.id;
    await row.locator('[aria-current=page]').waitFor();
    const snap = await (await fetch(branchURL)).json();
    assert.deepEqual(snap.turns.map(t=>t.turn_id),['turn_one']);
    assert.ok(snap.items.some(i=>i.tool_result?.output===longOutput));
    await action(row,'分享对话');
    const preview = modal.getByRole('textbox',{name:'分享正文'});
    assert.match(await preview.inputValue(),/核对两个并行读取/);
    assert.doesNotMatch(await preview.inputValue(),/第一项的输出|检查缺失文件/);
    await preview.fill('仅分享这一句');
    const download = page.waitForEvent('download');
    await modal.getByRole('button',{name:'下载 Markdown'}).click();
    const file = await download;
    assert.match(file.suggestedFilename(),/\.md$/);
    assert.equal(await readFile(await file.path(),'utf8'),'仅分享这一句');
    await modal.getByRole('button',{name:'关闭'}).click();
    await action(row,'永久删除');
    await page.keyboard.press('Escape');
    assert.equal((await fetch(branchURL)).status,200);
    await page.locator('#promptInput').fill('分支专有输入');
    await page.locator('#sendBtn').click();
    await page.waitForFunction(() => document.querySelector('#timeline')?.textContent.includes('分支专有输入') && document.querySelector('#statusPill').textContent==='空闲');
    assert.ok(!(await (await fetch(url+'/api/v1/conversations/conv_test')).json()).items.some(i=>i.message?.text==='分支专有输入'));
    await page.setViewportSize({width:390,height:760});
    await page.locator('#sidebar').click();
    await action(row,'永久删除');
    await modal.getByRole('button',{name:'永久删除',exact:true}).click();
    await row.waitFor({state:'detached'});
    assert.equal((await fetch(branchURL)).status,404);
    await page.waitForFunction(() => document.querySelector('#crumb').textContent==='分支验收源');
    await page.locator('#promptInput').fill('继续编辑');
  });

  for (const width of [1280, 390]) {
    await t.test(width + 'px 聊天正文按轮复制、回看及分支续聊', async t => {
      const context = await browser.newContext({ viewport: { width, height: 800 }, hasTouch: width < 500, timezoneId: 'Asia/Shanghai', serviceWorkers: 'block' });
      t.after(() => context.close());
      await context.addInitScript(() => {
        Object.defineProperty(navigator, 'clipboard', { value: {
          writeText(value) {
            return new Promise(resolve => window.finishClipboardWrite = () => { window.copiedReply = value; resolve(); });
          },
        } });
      });
      const page = await context.newPage();
      page.setDefaultTimeout(6000);
      await page.goto(url);
      if (width < 500) await page.locator('#sidebar').click();
      const source = page.locator('#history [data-id="conv_test"]');
      await source.locator('.hist').click();
      const timeline = page.locator('#timeline');
      await timeline.getByText('早期记录', { exact: true }).waitFor();
      const actions = timeline.getByRole('group', { name: '本轮操作', exact: true });
      const first = actions.first();
      const time = first.locator('time');
      const ended = new Date(baseTime + 5500);
      assert.equal(await time.getAttribute('datetime'), ended.toISOString());
      assert.equal(await time.textContent(), ended.toLocaleTimeString('en-GB', { timeZone: 'Asia/Shanghai', hour: '2-digit', minute: '2-digit' }));
      assert.match(await first.innerText(), /5\.5s/);
      const toolEnd = timeline.getByText('✓ 工具结果: read_alpha', { exact: true }).first();
      const nextPrompt = timeline.getByText(failureTitle, { exact: true });
      const before = (a, b) => a.evaluate((el, other) => Boolean(el.compareDocumentPosition(other) & Node.DOCUMENT_POSITION_FOLLOWING), b);
      assert.ok(await before(toolEnd, await first.elementHandle()));
      assert.ok(await before(first, await nextPrompt.elementHandle()));
      assert.equal(await actions.nth(1).getByRole('button', { name: '复制本轮回复' }).count(), 0);
      await first.getByRole('button', { name: '复制本轮回复' }).click();
      await page.waitForFunction(() => typeof window.finishClipboardWrite === 'function');
      assert.doesNotMatch(await first.innerText(), /已复制/);
      await page.evaluate(() => window.finishClipboardWrite());
      await first.getByText('已复制').waitFor();
      assert.equal(await page.evaluate(() => window.copiedReply), Array.from({length: 48}, (_, i) => '步骤 ' + i).join('\n\n'));

      const runs = actions.nth(1).getByRole('button', { name: '查看本轮运行记录' });
      await runs.click();
      await page.locator('#runHeading').getByText(failureTitle, {exact: true}).waitFor();
      assert.equal(await page.locator('#runHeading').evaluate(el => el === document.activeElement), true);
      await page.locator('#tabChat').click();
      assert.equal(await runs.evaluate(el => el === document.activeElement), true);

      const fork = first.getByRole('button', { name: '从此处分支' });
      const route = '**/conv_test/branches';
      await page.route(route, r => r.fulfill({status: 503, body: '暂时无法创建分支'}));
      await fork.click();
      await first.getByText('暂时无法创建分支', {exact: true}).waitFor();
      await page.unroute(route);
      const created = page.waitForResponse(r => r.url().endsWith('/conv_test/branches') && r.request().method() === 'POST');
      if (width < 500) await fork.tap();
      else { await fork.focus(); await page.keyboard.press('Enter'); }
      const response = await created;
      assert.deepEqual(response.request().postDataJSON(), { through_turn_id: 'turn_one' });
      const branch = await response.json();
      await page.waitForFunction(() => document.activeElement === document.querySelector('#promptInput'));
      await timeline.getByText('步骤 47', { exact: true }).waitFor();
      assert.equal(await actions.count(), 1);
      assert.equal(await nextPrompt.count(), 0);
      const prompt = '从第一轮继续 ' + width;
      await page.keyboard.type(prompt);
      await page.locator('#sendBtn').click();
      await timeline.getByText(prompt, { exact: true }).waitFor();
      await actions.nth(1).waitFor();
      const snap = async id => (await fetch(url + '/api/v1/conversations/' + id)).json();
      assert.ok((await snap(branch.id)).items.some(i => i.message?.text === prompt));
      assert.ok(!(await snap('conv_test')).items.some(i => i.message?.text === prompt));
    });
  }

  await t.test('手机上传截图、桌面实时预览下载、交付报告和分支恢复', async t => {
    const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aV70AAAAASUVORK5CYII=', 'base64');
    const report = '附件报告：图片已读取。';
    let imageURL;
    const upstream = createModelServer(async (req,res) => {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const {messages} = JSON.parse(Buffer.concat(chunks).toString());
      const user = messages.find(m => m.role === 'user');
      imageURL = user.content.find(part => part.type === 'image_url')?.image_url.url;
      const directory = messages[0].content.match(/\.aura\/conversations\/[\w-]+\/exports\/[\w-]+/)[0];
      const message = messages.some(m => m.role === 'tool') ? {role:'assistant',content:'报告已生成。'}
        : {role:'assistant',tool_calls:[{id:'write-report',type:'function',function:{name:'write_file',
          arguments:JSON.stringify({path:directory+'/报告.txt', content:report})}}]};
      res.setHeader('Content-Type','application/json');
      res.end(JSON.stringify({choices:[{message}]}));
    }).listen(0,'127.0.0.1');
    await once(upstream,'listening');
    t.after(() => new Promise(resolve => upstream.close(resolve)));
    const api = url+'/api/v1/';
    const request = (method,body) => ({method,headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
    const provider = {preset_id:'custom', name:'附件测试', protocol:'openai', base_url:'http://127.0.0.1:'+upstream.address().port,
      api_key:'fixture', default_model:'test-vision',models:['test-vision'],enabled:true};
    assert.ok((await fetch(api+'models/providers/file-test',request('PUT',provider))).ok);
    const created = await fetch(api+'conversations',request('POST',{title:'附件验收',model_target:{provider_id:'file-test',model:'test-vision'}}));
    assert.ok(created.ok);
    const {id} = await created.json();
    const endpoint = api+'conversations/'+id;
    const phone = await browser.newPage({viewport:{width:390,height:780}});
    const desktop = await browser.newPage({viewport:{width:1280,height:850}});
    t.after(() => phone.close());
    t.after(() => desktop.close());
    for (const page of [phone,desktop]) {
      page.setDefaultTimeout(7000);
      await page.goto(url);
      if (page === phone) await page.locator('#sidebar').click();
      await page.locator('#history .hist').filter({hasText:'附件验收'}).click();
      await page.waitForFunction(() => document.querySelector('#statusPill').textContent === '空闲');
    }
    async function choose(files) {
      const picking = phone.waitForEvent('filechooser');
      await phone.getByRole('button',{name:'添加附件'}).click();
      await (await picking).setFiles(files);
    }
    const file = {name:'截图.png',mimeType:'image/png',buffer:png};
    await choose([file,{name:'移除.txt',mimeType:'text/plain',buffer:Buffer.from('draft')}]);
    await phone.getByRole('button',{name:'移除 移除.txt'}).click();
    await phone.locator('#sendBtn').click();
    const card = (page,name) => page.locator('.attachment-card').filter({hasText:name});
    const screenshot = card(desktop,'截图.png');
    await screenshot.getByRole('button',{name:'预览'}).click();
    await desktop.waitForFunction(() => document.querySelector('#attachmentBody img')?.naturalWidth === 1);
    await desktop.keyboard.press('Escape');
    const output = card(phone,'报告.txt');
    await output.getByRole('button',{name:'预览'}).click();
    await phone.locator('#attachmentBody').getByText(report).waitFor();
    await phone.getByRole('button',{name:'关闭附件预览'}).click();
    const captured = phone.waitForEvent('download');
    await output.getByRole('button',{name:'下载'}).click();
    const download = await captured;
    assert.equal(download.suggestedFilename(),'报告.txt');
    assert.equal(await readFile(await download.path(),'utf8'),report);
    assert.equal(imageURL,'data:image/png;base64,'+png.toString('base64'));
    const snapshot = await (await fetch(endpoint)).json();
    const ref = snapshot.items.find(i => i.message?.role==='user').message.attachments[0];
    assert.equal((await fetch(api+'conversations/conv_test/attachments/'+ref.id)).status,404);
    const branch = await (await fetch(endpoint+'/branches',request('POST',{through_turn_id:snapshot.turns[0].turn_id}))).json();
    assert.ok(branch.id);
    assert.ok((await fetch(endpoint,{method:'DELETE'})).ok);
    await stop();
    await start();
    const branchURL = api+'conversations/'+branch.id;
    const restored = await (await fetch(branchURL)).json();
    const attachments = restored.items.flatMap(item=>item.message?.attachments || []);
    assert.deepEqual(attachments.map(f=>f.name),['截图.png','报告.txt']);
    for (const [idx,expected] of [png,Buffer.from(report)].entries()) {
      const response = await fetch(branchURL+'/attachments/'+attachments[idx].id);
      assert.ok(response.ok);
      assert.deepEqual(Buffer.from(await response.arrayBuffer()),expected);
    }
  });

});
