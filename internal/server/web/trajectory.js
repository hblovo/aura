// 轮次和步骤都来自会话快照或同序的增量事件。选中的详情属于当前浏览器。
class RunTrajectory {
  constructor() {
    this.turns = new Map();
    this.turnID = null;
    this.stepID = null;
    this.dirty = true;
    this.overviewOffset = 0;
    this.stepsOffset = 0;
    $("runBack").onclick = () => this.back();
  }

  reset() {
    this.turns.clear();
    this.turnID = null;
    this.stepID = null;
    this.overviewOffset = 0;
    this.stepsOffset = 0;
    this.dirty = true;
    $("runsPane").scrollTop = 0;
    $("runDiagnostics").open = false;
    $("runTurnsList").replaceChildren();
    $("runStepList").replaceChildren();
    $("runStep").replaceChildren();
  }

  replace(turns, items) {
    this.turns.clear();
    for (const turn of turns) this.recordTurn(turn);
    for (const item of items) this.recordItem(item);
    this.dirty = true;
  }

  prepend(turns, items) {
    for (const turn of turns) this.recordTurn(turn);
    for (const item of items) this.recordItem(item);
    this.dirty = true;
  }

  getTurn(id) {
    if (!this.turns.has(id)) {
      this.turns.set(id, { id, record: {}, title: '', steps: new Map(), calls: new Map(), firstItemAt: 0 });
    }
    return this.turns.get(id);
  }

  recordTurn(record) {
    this.getTurn(record.turn_id).record = record;
    if (this.turnID === null || this.turnID === record.turn_id) this.dirty = true;
  }

  recordItem(item) {
    const turn = this.getTurn(item.turn_id || '');
    if (!turn.firstItemAt) turn.firstItemAt = item.created_at;
    if (!turn.title && item.message?.role === 'user') {
      turn.title = item.message.text.trim().split(/\r?\n/, 1)[0];
    }
    const callID = item.tool_result?.call_id;
    const call = callID && turn.id && turn.calls.get(callID);
    if (call && !call.result) {
      call.result = item;
    } else {
      const step = { item, result: null };
      turn.steps.set(item.id, step);
      if (item.tool_call?.call_id) turn.calls.set(item.tool_call.call_id, step);
    }
    if (this.turnID === null || this.turnID === turn.id) this.dirty = true;
  }

  showTurn(id) {
    this.turnID = id;
    this.stepID = null;
    this.overviewOffset = 0;
    this.dirty = true;
    switchTab("runs");
    $("runsPane").scrollTop = 0;
    $("runHeading").focus({ preventScroll: true });
  }

  open(row) {
    const key = row.dataset.key;
    const offset = row.getBoundingClientRect().top - $("runsPane").getBoundingClientRect().top;
    if (this.turnID === null) {
      this.overviewOffset = offset;
      this.turnID = key;
    } else {
      this.stepsOffset = offset;
      this.stepID = key;
    }
    this.dirty = true;
    this.render();
    $("runsPane").scrollTop = 0;
    $("runHeading").focus({ preventScroll: true });
  }

  back() {
    const fromStep = this.stepID !== null;
    const key = fromStep ? this.stepID : this.turnID;
    if (fromStep) this.stepID = null;
    else this.turnID = null;
    this.dirty = true;
    this.render();
    const list = $(fromStep ? "runStepList" : "runTurnsList");
    const row = Array.from(list.children).find(row => row.dataset.key === key);
    if (row) {
      row.focus({ preventScroll: true });
      const pane = $("runsPane");
      const offset = row.getBoundingClientRect().top - pane.getBoundingClientRect().top;
      pane.scrollTop += offset - (fromStep ? this.stepsOffset : this.overviewOffset);
    }
  }

  render() {
    if (!this.dirty) return;
    this.dirty = false;
    const turn = this.turns.get(this.turnID);
    const step = turn?.steps.get(this.stepID);
    if (!turn) this.turnID = null;
    if (!step) this.stepID = null;
    $("runOverview").hidden = !!turn;
    $("runTurn").hidden = !turn || !!step;
    $("runStep").hidden = !step;
    $("runBack").hidden = !turn;
    writeRunText($("runBack"), step ? '返回步骤' : '返回轮次');
    if (!turn) {
      writeRunText($("runHeading"), '轮次回看');
      const ordered = [...this.turns.values()].sort((a, b) =>
        (b.record.started_at || b.firstItemAt) - (a.record.started_at || a.firstItemAt));
      this.renderRows($("runTurnsList"), ordered.map(t => ({
        key: t.id, title: runTurnTitle(t), subtitle: runTurnMetrics(t),
        badge: turnStatusLabel(t.record.status), kind: t.record.status || '',
      })), '暂无轮次记录');
    } else if (!step) {
      writeRunText($("runHeading"), runTurnTitle(turn));
      writeRunText($("runTurnMetrics"), runTurnMetrics(turn));
      $("runTurnError").hidden = !turn.record.error;
      writeRunText($("runTurnError"), turn.record.error || '');
      const range = runTimeRange(turn);
      this.renderRows($("runStepList"), Array.from(turn.steps.values(), entry => {
        const { item } = entry;
        const preview = item.context_summary?.text || item.message?.text || item.message?.reasoning || item.error?.message || '';
        return {
          key: item.id, title: runStepName(entry), subtitle: preview.trim().split('\n', 1)[0].slice(0, 140),
          clock: formatClock(item.created_at), track: runStepTrack(entry, range),
          badge: runToolStatus(turn, entry), kind: item.kind,
        };
      }), '等待步骤写入记录');
    } else {
      writeRunText($("runHeading"), runStepName(step));
      this.renderDetail(turn, step);
    }
  }

  renderRows(list, rows, emptyText) {
    const previous = new Map(Array.from(list.children, row => [row.dataset.key, row]));
    if (!rows.length) {
      if (!previous.get(undefined)) {
        const empty = document.createElement('p');
        empty.className = 'run-empty';
        empty.textContent = emptyText;
        list.replaceChildren(empty);
      }
      return;
    }
    for (const [i, data] of rows.entries()) {
      let row = previous.get(data.key);
      previous.delete(data.key);
      if (!row) {
        row = document.createElement('button');
        row.type = 'button';
        row.dataset.key = data.key;
        row.innerHTML = '<span class="run-clock"></span><strong></strong><span class="run-badge"></span><small></small><span class="run-track" aria-hidden="true"><i></i></span>';
        row.onclick = () => this.open(row);
      }
      row.className = 'trajectory-row ' + data.kind;
      const [clock, title, badge, subtitle, track] = row.children;
      clock.hidden = !data.clock;
      writeRunText(clock, data.clock || '');
      writeRunText(title, data.title);
      badge.className = 'run-badge ' + (data.badge === '失败' ? 'failed' : data.kind);
      badge.hidden = !data.badge;
      writeRunText(badge, data.badge);
      subtitle.hidden = !data.subtitle;
      writeRunText(subtitle, data.subtitle);
      track.hidden = !data.track;
      if (data.track) {
        track.firstChild.style.left = data.track.left + '%';
        track.firstChild.style.width = data.track.width + '%';
      }
      if (list.children[i] !== row) list.insertBefore(row, list.children[i] || null);
    }
    for (const row of previous.values()) row.remove();
  }

  renderDetail(turn, step) {
    const { item, result } = step;
    const call = item.tool_call;
    const reply = result?.tool_result || item.tool_result;
    const fields = [['记录时间', runTimestamp(item.created_at)]];
    if (item.message) {
      fields.push(['正文', item.message.text]);
      if (item.message.reasoning) fields.push(['思考', item.message.reasoning]);
    }
    if (call || reply) {
      fields.push(['调用 ID', (call || reply).call_id], ['状态', runToolStatus(turn, step)]);
      if (call) fields.push(['输入参数', JSON.stringify(call.arguments, null, 2)]);
      if (call?.reasoning_content) fields.push(['思考', call.reasoning_content]);
      if (result) {
        fields.push(['结果记录时间', runTimestamp(result.created_at)]);
        if (item.created_at && result.created_at >= item.created_at) {
          fields.push(['调用至结果的记录间隔', formatDuration(result.created_at - item.created_at)]);
        }
      }
      if (reply) fields.push([reply.is_error ? '错误输出' : '输出', reply.output]);
    }
    if (item.context_summary) fields.push(['上下文摘要', item.context_summary.text]);
    if (item.error) fields.push(['错误信息', item.error.message]);
    const panel = $("runStep");
    for (const [i, [label, value]] of fields.entries()) {
      let block = panel.children[i];
      if (!block) {
        block = document.createElement('div');
        block.append(document.createElement('h3'), document.createElement('pre'));
        panel.append(block);
      }
      writeRunText(block.firstChild, label);
      writeRunText(block.lastChild, value ?? '—');
    }
    while (panel.children.length > fields.length) panel.lastChild.remove();
  }
}

function writeRunText(el, value) {
  if (el.textContent !== value) el.textContent = value;
}

function runTimestamp(ms) {
  return ms ? new Date(ms).toLocaleDateString() + ' ' + formatClock(ms) : '—';
}

function runTurnTitle(turn) {
  if (turn.record.compaction) return '压缩上下文';
  return turn.id ? turn.title || turn.id : '历史记录（未标记轮次）';
}

function runTurnMetrics(turn) {
  const { started_at, first_token_at, updated_at, status } = turn.record;
  const parts = [runTimestamp(started_at || turn.firstItemAt), turn.steps.size + ' 个步骤'];
  if (started_at && first_token_at) parts.push('首字 ' + formatDuration(first_token_at - started_at));
  if (started_at && updated_at && status && status !== 'running') parts.push('总计 ' + formatDuration(updated_at - started_at));
  return parts.join(' · ');
}

function runStepName({ item }) {
  if (item.context_summary) return '上下文摘要';
  if (item.tool_call) return item.tool_call.name;
  if (item.tool_result) return item.tool_result.name + '（结果）';
  if (item.error) return '错误';
  return item.message?.role === 'user' ? '用户' : '助手';
}

function runToolStatus(turn, { item, result }) {
  const reply = result?.tool_result || item.tool_result;
  if ((result || item).id.startsWith('recovery_result_')) return '结果未知';
  if (reply) return reply.is_error ? '失败' : '成功';
  if (item.tool_call) return turn.record.status === 'running' ? '等待结果' : '未记录结果';
  return '';
}

// 所有步骤共用同一时间轴，圆点表示一次写入，线段连接调用和结果的记录时刻。
function runTimeRange(turn) {
  let start = turn.record.started_at || Infinity;
  let end = turn.record.updated_at || 0;
  for (const { item, result } of turn.steps.values()) {
    if (item.created_at) start = Math.min(start, item.created_at);
    end = Math.max(end, item.created_at || 0, result?.created_at || 0);
  }
  return { start, end };
}

function runStepTrack({ item, result }, { start, end }) {
  if (!item.created_at || end < start) return null;
  const duration = end - start || 1;
  return {
    left: 100 * (item.created_at - start) / duration,
    width: 100 * Math.max(0, (result?.created_at || item.created_at) - item.created_at) / duration,
  };
}
