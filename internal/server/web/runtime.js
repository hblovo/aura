const icons = {
  extensions:'<rect x="3" y="3" width="7" height="7" rx="1.8"/><rect x="3" y="14" width="7" height="7" rx="1.8"/><rect x="14" y="14" width="7" height="7" rx="1.8"/><path d="M17.5 3v7M14 6.5h7"/>',
  reload:'<path d="M20 11a8 8 0 1 0-2 6M20 5v6h-6"/>',
  edit: '<path d="M13 5H5v14h14v-8M10 14l1-4 7-7 3 3-7 7z"/>',
  search: '<circle cx="10.5" cy="10.5" r="6.5"/><path d="m16 16 5 5"/>',
  mac: '<rect x="3" y="4" width="18" height="13" rx="2"/><path d="M8 21h8m-4-4v4"/>',
  sidebar: '<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M9 4v16"/>',
  folder: '<path d="M3 7V5h6l2 2h10v12H3z"/>',
  up: '<path d="M12 19V5m-6 6 6-6 6 6"/>',
  inspect:'<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M15 4v16"/>',
  close:'<path d="m6 6 12 12M18 6 6 18"/>',
  chevron:'<path d="m7 10 5 5 5-5"/>',
  appearance:'<circle cx="12" cy="12" r="8.2"/><path fill="currentColor" stroke="none" d="M12 4a8 8 0 0 1 0 16z"/>',
  prompt:'<rect x="3" y="4.5" width="18" height="15" rx="3"/><path d="m6.5 9 3 3-3 3m6 0H17"/>',
  stop:'<rect x="6" y="6" width="12" height="12" rx="2" fill="currentColor" stroke="none"/>',
  copy:'<rect x="8" y="8" width="12" height="13" rx="2"/><path d="M15 8V5a2 2 0 0 0-2-2H5a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h3"/>',
  activity:'<polyline points="22 12 18 12 15 21 9 3 6 12 2 12"/>'
};

function icon(name) {
  return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.55" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">'+icons[name]+'</svg>';
}
document.querySelectorAll('[data-icon]').forEach(el=>el.innerHTML=icon(el.dataset.icon));

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

if (location.hash.startsWith("#token=")) {
  const t = decodeURIComponent(location.hash.slice("#token=".length));
  if (t) localStorage.setItem("aura_token", t);
  history.replaceState(null, "", location.pathname);
}

let token = localStorage.getItem("aura_token") || "";
let activeConvId = "";
let conversationModelTarget = null;
let conversationEffortChoices = [];
let conversationHarnessID = "builtin";
let activeSessionId = "";
let convListReqSeq = 0;
let lastReviewHash = "";
let lastReviewedFiles = [];
let gitWorkspaceRoot = "";
let gitFiles = [];
let gitFilter = "modified";
let selectedDiffPath = "";
let selectedDiffSnap = null;
let gitActionMenuAnchor = null;
let gitToastTimer = null;
let inspectorWidth = Number(localStorage.getItem("aura_inspector_width")) || 0;
let ws = null;
let reconnectTimer = null;
let currentStatus = "idle";
let contextBudget;
let pendingCompaction = "";
const conversationDrafts = new Map();
let activePhase = "等待输入";
let activeTurnId = "";
let activeTurnCompacting = false;
let activeTurnStartedAt = 0;
let activeTurns = [];
let activePendingInputs = [];
let queueSynced = false;
let activeMCPServers = [];
let runTrace = [];
let activityTimer = null;
let inspectorTab = "";
let reviewedChatTurnID = "";
const pendingApprovals = new Map();

const $ = (id) => document.getElementById(id);
const authOverlay = $("authOverlay");
const trajectory = new RunTrajectory();

function headers() {
  return { "Content-Type": "application/json", "Authorization": "Bearer " + token };
}

async function api(path, opts = {}) {
  const res = await fetch(path, { ...opts, headers: { ...headers(), ...(opts.headers || {}) } });
  if (res.status === 401) {
    authOverlay.style.display = "flex";
    throw new Error("unauthorized");
  }
  if (!res.ok) throw new Error(await res.text());
  return res.json();
}

function formatDuration(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "—";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  const sec = ms / 1000;
  if (sec < 60) return `${sec.toFixed(1)}s`;
  const min = Math.floor(sec / 60);
  const rem = (sec - min * 60).toFixed(0).padStart(2, "0");
  return `${min}m${rem}s`;
}

function formatClock(ms) {
  if (!ms) return "—";
  const d = new Date(ms);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  return `${hh}:${mm}:${ss}`;
}

function turnStatusLabel(status) {
  switch (status) {
    case "running": return "运行中";
    case "completed": return "已完成";
    case "interrupted": return "已中断";
    case "failed": return "失败";
    default: return status || "未知";
  }
}

function pushTrace(kind, label, coalesceKey = "", deltaChars = 0) {
  const now = Date.now();
  if (coalesceKey && runTrace.length > 0 && runTrace[0].coalesceKey === coalesceKey) {
    runTrace[0].count += 1;
    runTrace[0].chars += deltaChars;
    runTrace[0].at = now;
    runTrace[0].label = `${label} ×${runTrace[0].count} (${runTrace[0].chars} 字)`;
  } else {
    runTrace.unshift({
      at: now,
      kind,
      coalesceKey,
      count: 1,
      chars: deltaChars,
      label: coalesceKey ? `${label} ×1 (${deltaChars} 字)` : label,
    });
    if (runTrace.length > 40) runTrace.length = 40;
  }
  if (inspectorTab === "runs") {
    renderRunInspector();
    renderRunDiagnostics();
  }
}

function updateActivityTick() {
  const running = currentStatus === "running";
  $("turnActivity").hidden = !running;
  if (running) {
    const elapsed = activeTurnStartedAt ? Math.max(0, Date.now() - activeTurnStartedAt) : 0;
    $("turnActivityLabel").textContent = activePhase;
    $("turnActivityTimer").textContent = formatDuration(elapsed);
  }
  if (inspectorTab === "runs") renderRunInspector();
}

function syncActivityTimer() {
  if (currentStatus === "running") {
    if (!activeTurnStartedAt) activeTurnStartedAt = Date.now();
    if (activityTimer === null) {
      activityTimer = setInterval(updateActivityTick, 250);
    }
  } else if (activityTimer !== null) {
    clearInterval(activityTimer);
    activityTimer = null;
  }
  updateActivityTick();
}

function setPhase(phase) {
  activePhase = phase;
  updateActivityTick();
}

function renderContextBudget() {
  const usage = $("contextUsage");
  const button = $("compactContext");
  usage.hidden = contextBudget === undefined;
  button.hidden = !contextBudget;
  if (usage.hidden) return;
  if (!contextBudget) { usage.textContent = "引擎管理上下文"; usage.title = ""; return; }
  const format = n => n.toLocaleString("en-US");
  usage.textContent = "约 " + format(contextBudget.estimated) + " / " + format(contextBudget.limit) + " token";
  usage.title = "估算输入 token · 达到 " + format(contextBudget.threshold) + " 时自动压缩";
  button.disabled = !contextBudget.can_compact || currentStatus !== "idle" || pendingCompaction === activeConvId;
  button.title = "整理历史供后续推理使用，保留聊天原文";
}

$("compactContext").onclick = async () => {
  const id = activeConvId;
  pendingCompaction = id;
  renderContextBudget();
  try {
    await api("/api/v1/conversations/" + encodeURIComponent(id) + "/compact", {method:"POST"});
  } catch (err) {
    if (activeConvId === id) alert("无法启动压缩：" + err.message);
  } finally {
    if (pendingCompaction === id) pendingCompaction = "";
    renderContextBudget();
  }
};

function setStatus(status) {
  const prevStatus = currentStatus;
  currentStatus = status || "idle";
  renderContextBudget();
  const queued = activePendingInputs.length;
  const pill = $("statusPill");
  const label = currentStatus === "running" ? "运行中" : currentStatus === "idle" ? "空闲" : currentStatus;
  pill.textContent = queued > 0 ? `${label} · 排队 ${queued}` : label;
  $("mode").hidden = $("stopBtn").hidden = currentStatus !== "running";
  if (currentStatus !== "running") {
    activeTurnStartedAt = 0;
    if (currentStatus === "idle") activePhase = "等待输入";
  } else if (!activePhase || activePhase === "等待输入") {
    activePhase = "正在等待模型响应…";
  }
  syncActivityTimer();
  if (prevStatus !== currentStatus) {
    notifySessionState();
  }
}

function notifySessionState() {
  window.dispatchEvent(new CustomEvent("aura:session-state"));
}

window.auraGetSessionContext = () => ({
  convId: activeConvId,
  convTitle: $("crumb")?.textContent || "",
  harness: $("composer")?.dataset.harness || "builtin",
  status: currentStatus,
  activeTurnId,
  activeTurnCompacting,
  queueSynced,
  pendingInputs: activePendingInputs,
  mcpServers: activeMCPServers,
});

window.auraResyncSession = (convId) => {
  if (!convId || convId !== activeConvId) return;
  queueSynced = false;
  notifySessionState();
  connectWS(convId);
};

function getLogPath() {
  if (!activeConvId || !activeSessionId) return "";
  return `.aura/conversations/${activeConvId}/${activeSessionId}.jsonl`;
}

function renderRunInspector() {
  const badge = $("runStateBadge");
  const statusText = currentStatus === "running" ? "运行中" : currentStatus === "idle" ? "空闲" : currentStatus;
  const queued = activePendingInputs.length;
  badge.textContent = queued > 0 ? `${statusText} · 排队 ${queued}` : statusText;
  $("runPhaseText").textContent = currentStatus === "running"
    ? `${activePhase} (${formatDuration(activeTurnStartedAt ? Date.now() - activeTurnStartedAt : 0)})`
    : activePhase;
  const logPath = getLogPath();
  $("runLogPath").textContent = logPath || "—";
  $("runLogPath").title = logPath || "";
  $("copyLogPathBtn").disabled = !logPath;
  $("copyTailCmdBtn").disabled = !logPath;

  trajectory.render();
}

function renderRunDiagnostics() {
  if (!$("runDiagnostics").open) return;
  const eventsEl = $("runEventList");
  eventsEl.replaceChildren();
  if (runTrace.length === 0) {
    const empty = document.createElement("div");
    empty.className = "run-empty";
    empty.textContent = "等待 WebSocket 事件…";
    eventsEl.appendChild(empty);
  } else {
    runTrace.forEach((ev) => {
      const row = document.createElement("div");
      row.className = "run-event-row";
      const timeSpan = document.createElement("span");
      timeSpan.className = "run-event-time";
      timeSpan.textContent = formatClock(ev.at);
      const desc = document.createElement("span");
      desc.className = "run-event-desc";
      desc.textContent = ev.label;
      row.append(timeSpan, desc);
      eventsEl.appendChild(row);
    });
  }
}

function renderApprovals() {
  const container = $("approvals");
  container.innerHTML = "";
  pendingApprovals.forEach((req) => {
    const card = document.createElement("div");
    card.className = "approval-card";

    const title = document.createElement("div");
    title.style.cssText = "font-size:13px;font-weight:700;color:var(--warn);";
    title.textContent = `⚠ 高危命令需要审批 (${req.reason})`;

    const cmd = document.createElement("div");
    cmd.className = "approval-cmd";
    cmd.textContent = req.summary;

    const actions = document.createElement("div");
    actions.className = "actions";
    const allowBtn = document.createElement("button");
    allowBtn.className = "btn ok";
    allowBtn.textContent = "允许执行";
    allowBtn.onclick = () => resolveApproval(req.id, true);

    const denyBtn = document.createElement("button");
    denyBtn.className = "btn danger";
    denyBtn.textContent = "拒绝";
    denyBtn.onclick = () => resolveApproval(req.id, false);

    actions.append(allowBtn, denyBtn);
    card.append(title, cmd, actions);
    container.appendChild(card);
  });
}

async function resolveApproval(approvalId, approved) {
  const convId = activeConvId;
  if (!convId) return;
  await api(`/api/v1/conversations/${encodeURIComponent(convId)}/approvals/${encodeURIComponent(approvalId)}`, {
    method: "POST",
    body: JSON.stringify({ approved }),
  });
  if (activeConvId === convId) {
    pendingApprovals.delete(approvalId);
    renderApprovals();
  }
}

const rawMarkdownMap = new WeakMap();
const pendingRenderFrames = new WeakMap();

function renderMarkdownInto(el, rawText, immediate = false) {
  const value = rawText || "";
  rawMarkdownMap.set(el, value);
  const paint = () => {
    pendingRenderFrames.delete(el);
    const latest = rawMarkdownMap.get(el) || "";
    if (!latest) {
      el.textContent = "";
      return;
    }
    if (typeof window.auraRenderMarkdown === "function") {
      el.innerHTML = window.auraRenderMarkdown(latest);
    } else {
      el.textContent = latest;
    }
  };
  if (immediate) {
    const rafId = pendingRenderFrames.get(el);
    if (rafId !== undefined) cancelAnimationFrame(rafId);
    paint();
    return;
  }
  if (!pendingRenderFrames.has(el)) {
    pendingRenderFrames.set(el, requestAnimationFrame(() => {
      paint();
      $("conversation").scrollTop = $("conversation").scrollHeight;
    }));
  }
}

function appendMarkdownDelta(el, delta) {
  const next = (rawMarkdownMap.get(el) || "") + delta;
  renderMarkdownInto(el, next, false);
}

function ensureAssistantParts(div) {
  let thinking = div.querySelector(":scope > .thinking");
  let body = div.querySelector(":scope > .msg-body");
  if (!body) {
    const existingText = !thinking ? div.textContent : "";
    if (!thinking) div.textContent = "";
    body = document.createElement("div");
    body.className = "msg-body md";
    if (existingText) renderMarkdownInto(body, existingText, true);
    div.appendChild(body);
  }
  return { thinking, body };
}

function ensureThinkingBlock(div, openByDefault, live) {
  const { body } = ensureAssistantParts(div);
  let details = div.querySelector(":scope > .thinking");
  if (!details) {
    details = document.createElement("details");
    details.className = "thinking" + (live ? " is-live" : "");
    details.open = Boolean(openByDefault);
    const summary = document.createElement("summary");
    summary.textContent = live ? "思考中…" : "思考过程";
    summary.addEventListener("click", () => {
      details.dataset.userToggled = "true";
    });
    const content = document.createElement("div");
    content.className = "thinking-body md md-compact";
    details.append(summary, content);
    div.insertBefore(details, body);
  } else {
    details.classList.toggle("is-live", Boolean(live));
    const summary = details.querySelector(":scope > summary");
    if (summary) summary.textContent = live ? "思考中…" : "思考过程";
  }
  return details;
}

function getChatTurn(turnID) {
  if (!turnID) return $("timeline");
  const id = "chat-turn-" + turnID;
  let group = $(id);
  if (!group) {
    group = document.createElement("div");
    group.id = id;
    group.className = "chat-turn";
    $("timeline").append(group);
  }
  return group;
}

function renderTurnActions(turn) {
  if (!turn.turn_id || turn.status === "running") return;
  const group = getChatTurn(turn.turn_id);
  if (group.querySelector(".turn-actions")) return;
  const actions = document.createElement("div");
  actions.className = "turn-actions";
  actions.setAttribute("role", "group");
  actions.setAttribute("aria-label", "本轮操作");
  const feedback = document.createElement("span");
  feedback.setAttribute("role", "status");

  function action(label, markup, onClick) {
    const button = document.createElement("button");
    button.type = "button";
    button.title = label;
    button.setAttribute("aria-label", label);
    button.innerHTML = markup;
    button.onclick = onClick;
    actions.append(button);
    return button;
  }

  const steps = trajectory.turns.get(turn.turn_id).steps;
  const replies = Array.from(steps.values(), ({item}) => item.message?.role === "assistant" && item.message.text).filter(Boolean);
  if (replies.length) {
    action("复制本轮回复", icon("copy"), async () => {
      feedback.textContent = "";
      try {
        await navigator.clipboard.writeText(replies.join("\n\n"));
        feedback.textContent = "已复制";
      } catch {
        feedback.textContent = "复制失败，请检查剪贴板权限";
      }
    });
  }
  const fork = action("从此处分支", conversationIcon("fork") + "<span>从此处分支</span>", async () => {
    fork.disabled = true;
    feedback.textContent = "正在创建分支…";
    try {
      await openConversationBranch(activeConvId, turn.turn_id);
    } catch (err) {
      feedback.textContent = err.message;
    } finally {
      fork.disabled = false;
    }
  });

  const opening = Array.from(steps.values()).find(({item}) => item.message?.role === "user")?.item.message;
  if (opening) {
    const rewind = action("回退并编辑本轮", icon("edit") + "<span>回退编辑</span>", async () => {
      rewind.disabled = true;
      try {
        await openConversationBranch(activeConvId, turn.turn_id, null, opening);
      } catch (err) {
        feedback.textContent = err.message;
      } finally {
        rewind.disabled = false;
      }
    });
    rewind.title = "在新会话中编辑本轮提问，保留原会话";
  }
  if (turn.error && !Array.from(steps.values()).some(({item}) => item.error)) {
    const error = document.createElement("div");
    error.className = "msg error";
    error.textContent = turn.error;
    group.append(error);
  }

  const runs = action("查看本轮运行记录", icon("activity"), () => {
    trajectory.showTurn(turn.turn_id);
    reviewedChatTurnID = turn.turn_id;
  });
  runs.className = "turn-record";
  if (turn.updated_at) {
    const time = document.createElement("time");
    time.dateTime = new Date(turn.updated_at).toISOString();
    time.textContent = formatClock(turn.updated_at).slice(0, 5);
    runs.append(time);
    const details = [turnStatusLabel(turn.status) + " " + runTimestamp(turn.updated_at)];
    if (turn.started_at && turn.updated_at >= turn.started_at) {
      const duration = formatDuration(turn.updated_at - turn.started_at);
      const elapsed = document.createElement("span");
      elapsed.className = "turn-duration";
      elapsed.textContent = duration;
      runs.append(elapsed);
      details.push("耗时 " + duration);
    }
    runs.title += " · " + details.join(" · ");
    runs.setAttribute("aria-description", details.join("，"));
  }
  actions.append(feedback);
  group.append(actions);
}

function renderDelta(timeline, itemId, delta, deltaKind) {
  if (!itemId || !delta) return;
  let div = timeline.querySelector(`[data-item-id="${CSS.escape(itemId)}"]`);
  if (!div) {
    div = document.createElement("div");
    div.className = "msg assistant";
    div.dataset.itemId = itemId;
    div.dataset.draft = "true";
    timeline.appendChild(div);
  } else if (!div.dataset.draft) {
    return;
  }

  if (deltaKind === "reasoning") {
    const details = ensureThinkingBlock(div, true, true);
    const body = details.querySelector(":scope > .thinking-body");
    appendMarkdownDelta(body, delta);
    body.scrollTop = body.scrollHeight;
    setPhase("正在思考…");
  } else {
    const { thinking, body } = ensureAssistantParts(div);
    if (thinking && thinking.classList.contains("is-live")) {
      thinking.classList.remove("is-live");
      const summary = thinking.querySelector(":scope > summary");
      if (summary) summary.textContent = "思考过程";
      if (!thinking.dataset.userToggled) thinking.open = false;
    }
    appendMarkdownDelta(body, delta);
    setPhase("正在生成回复…");
  }
}

function renderItem(item) {
  const timeline = getChatTurn(item.turn_id);
  const existing = item.id ? timeline.querySelector(`[data-item-id="${CSS.escape(item.id)}"]`) : null;
  if (item.kind === "message" && item.message) {
    let div = existing;
    if (!div) {
      div = document.createElement("div");
      if (item.id) div.dataset.itemId = item.id;
    }
    const isUser = item.message.role === "user";
    div.className = "msg " + (isUser ? "user" : "assistant");
    if (!existing || div.dataset.draft) timeline.insertBefore(div, timeline.querySelector("[data-draft]"));
    delete div.dataset.draft;
    if (isUser) {
      div.textContent = item.message.text || "";
    } else {
      const prevThinking = div.querySelector(":scope > .thinking");
      const preserveOpen = prevThinking?.dataset.userToggled === "true" && prevThinking.open;
      div.replaceChildren();
      if (item.message.reasoning) {
        const details = ensureThinkingBlock(div, preserveOpen, false);
        if (prevThinking?.dataset.userToggled === "true") details.dataset.userToggled = "true";
        renderMarkdownInto(details.querySelector(":scope > .thinking-body"), item.message.reasoning, true);
      }
      const { body } = ensureAssistantParts(div);
      renderMarkdownInto(body, item.message.text || "", true);
    }
    renderAttachments(div,activeConvId,item.message.attachments);
  } else if (existing) {
    return;
  } else if (item.kind === "context_summary" && item.context_summary) {
    const details = document.createElement("details");
    details.className = "tool context-summary";
    details.dataset.itemId = item.id;
    const label = document.createElement("summary");
    label.textContent = "上下文摘要";
    const text = document.createElement("p");
    text.textContent = item.context_summary.text;
    details.append(label, text);
    timeline.append(details);
  } else if (item.kind === "tool_call" && item.tool_call) {
    const details = document.createElement("details");
    details.className = "tool";
    if (item.id) details.dataset.itemId = item.id;
    const summary = document.createElement("summary");
    summary.textContent = `⚙ 工具调用: ${item.tool_call.name}`;
    const pre = document.createElement("pre");
    pre.textContent = JSON.stringify(item.tool_call.arguments, null, 2);
    details.append(summary, pre);
    timeline.insertBefore(details, timeline.querySelector("[data-draft]"));
    if (currentStatus === "running") setPhase(`正在执行工具 ${item.tool_call.name}…`);
  } else if (item.kind === "tool_result" && item.tool_result) {
    const details = document.createElement("details");
    details.className = "tool";
    if (item.id) details.dataset.itemId = item.id;
    const icon = item.tool_result.is_error ? "✖" : "✓";
    const summary = document.createElement("summary");
    summary.textContent = `${icon} 工具结果: ${item.tool_result.name}`;
    const pre = document.createElement("pre");
    pre.textContent = item.tool_result.output;
    details.append(summary, pre);
    timeline.insertBefore(details, timeline.querySelector("[data-draft]"));
    if (currentStatus === "running") setPhase("正在汇总工具结果…");
  } else if (item.kind === "error" && item.error) {
    const div = document.createElement("div");
    div.className = "msg error";
    if (item.id) div.dataset.itemId = item.id;
    div.textContent = "Error: " + item.error.message;
    timeline.insertBefore(div, timeline.querySelector("[data-draft]"));
  }
}

function applySnapshot(snap) {
  contextBudget = snap.context || null;
  activeSessionId = snap.session_id || "";
  const turns = snap.turns || [];
  activeTurns = Array.isArray(snap.turns) ? snap.turns.map((t) => ({ ...t })) : [];
  activeMCPServers = Array.isArray(snap.mcp_servers) ? snap.mcp_servers.map((s) => ({ ...s })) : [];
  activePendingInputs = Array.isArray(snap.pending_inputs)
    ? snap.pending_inputs.map((item) => ({
        ...item,
        attachments: Array.isArray(item.attachments) ? item.attachments.map((a) => ({ ...a })) : [],
      }))
    : [];
  queueSynced = true;
  runTrace = [];
  $("timeline").replaceChildren();
  (snap.items || []).forEach(renderItem);
  trajectory.replace(turns, snap.items || []);
  turns.forEach(renderTurnActions);
  let draftHasReasoning = false;
  let draftHasText = false;
  for (const item of snap.draft_items || []) {
    if (item?.id && item?.message?.reasoning) {
      renderDelta(getChatTurn(snap.active_turn_id), item.id, item.message.reasoning, "reasoning");
      draftHasReasoning = true;
    }
    if (item?.id && item?.message?.text) {
      renderDelta(getChatTurn(snap.active_turn_id), item.id, item.message.text, "text");
      draftHasText = true;
    }
  }
  pendingApprovals.clear();
  (snap.pending_approvals || []).forEach((a) => pendingApprovals.set(a.id, a));
  renderApprovals();

  $("conversation").scrollTop = $("conversation").scrollHeight;
  const runningTurn = turns.find(t => t.turn_id === snap.active_turn_id);
  activeTurnId = snap.active_turn_id || "";
  activeTurnCompacting = Boolean(runningTurn?.compaction);
  activeTurnStartedAt = runningTurn ? (runningTurn.started_at || runningTurn.updated_at || Date.now()) : 0;
  if (snap.status === "running") {
    if (pendingApprovals.size > 0) activePhase = "等待审批高危操作…";
    else if (draftHasText) activePhase = "正在生成回复…";
    else if (draftHasReasoning) activePhase = "正在思考…";
    else activePhase = "正在等待模型响应…";
  } else {
    activePhase = "等待输入";
  }
  setStatus(snap.status || "idle");
  notifySessionState();
  pushTrace("snapshot", `已同步快照 (${(snap.items || []).length} 条记录, ${activeTurns.length} 轮)`);
}

function teardownWS() {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  if (ws) {
    ws.onmessage = null;
    ws.onclose = null;
    ws.onerror = null;
    ws.close();
    ws = null;
  }
}

function scheduleReconnect(convId, delayMs = 1200) {
  if (activeConvId !== convId) return;
  teardownWS();
  queueSynced = false;
  setStatus("重新连接中…");
  notifySessionState();
  pendingApprovals.clear();
  renderApprovals();
  reconnectTimer = setTimeout(async () => {
    reconnectTimer = null;
    if (activeConvId !== convId) return;
    const rows = await loadConversations().catch(() => null);
    if (activeConvId !== convId || ws) return;
    if (rows && !rows.some(c => c.id === convId)) {
      await selectConversation(rows[0]?.id || "");
      return;
    }
    connectWS(convId);
  }, delayMs);
}

function connectWS(convId) {
  teardownWS();
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const socket = new WebSocket(`${proto}//${location.host}/api/v1/ws?conversation_id=${encodeURIComponent(convId)}&token=${encodeURIComponent(token)}`);
  ws = socket;
  let lastEventSeq = null;
  socket.onmessage = (ev) => {
    if (socket !== ws || activeConvId !== convId) return;
    let data;
    try {
      data = JSON.parse(ev.data);
    } catch {
      scheduleReconnect(convId, 200);
      return;
    }
    if (lastEventSeq === null) {
      const snap = data?.snapshot;
      if (data?.type !== "snapshot" || snap?.conversation_id !== convId || !Number.isSafeInteger(snap.event_seq)) {
        scheduleReconnect(convId, 200);
        return;
      }
      applySnapshot(snap);
      lastEventSeq = snap.event_seq;
      return;
    }
    if (data?.conversation_id !== convId || !Number.isSafeInteger(data.seq)) {
      scheduleReconnect(convId, 200);
      return;
    }
    if (data.seq <= lastEventSeq) return;
    if (data.seq !== lastEventSeq + 1) {
      scheduleReconnect(convId, 100);
      return;
    }
    lastEventSeq = data.seq;
    if (data.type === "execution_changed" || data.type === "turn_finished") {
      contextBudget = data.context || null;
      renderContextBudget();
    }
    if (data.type === "execution_changed") loadConversations();
    if (data.type === "turn_started") {
      activeTurnId = data.turn_id || "";
      activeTurnCompacting = Boolean(data.turn?.compaction);
      if (data.turn) trajectory.recordTurn(data.turn);
      activeTurnStartedAt = data.turn?.started_at || Date.now();
      activePhase = data.turn?.compaction ? "正在压缩上下文…" : "正在等待模型响应…";
      pushTrace("turn_started", `开始轮次 ${String(data.turn_id || "").slice(0, 14)}`);
      loadConversations();
      notifySessionState();
    }
    if (data.type === "queue_updated" && Array.isArray(data.pending_inputs)) {
      activePendingInputs = data.pending_inputs.map((item) => ({
        ...item,
        attachments: Array.isArray(item.attachments) ? item.attachments.map((a) => ({ ...a })) : [],
      }));
      setStatus(data.status || currentStatus);
      pushTrace("queue", `待处理队列更新 (${activePendingInputs.length} 条)`);
      notifySessionState();
    } else if (data.status) {
      setStatus(data.status);
    }
    if (data.type === "item_delta") {
      const kind = data.delta_kind || "text";
      renderDelta(getChatTurn(data.turn_id), data.item_id, data.delta, kind);
      $("conversation").scrollTop = $("conversation").scrollHeight;
      pushTrace(
        "item_delta",
        kind === "reasoning" ? "思考增量" : "文本增量",
        `delta:${data.item_id}:${kind}`,
        (data.delta || "").length,
      );
    }
    if (data.type === "item_added" && data.item) {
      trajectory.recordItem(data.item);
      renderItem(data.item);
      $("conversation").scrollTop = $("conversation").scrollHeight;
      if (data.item.kind === "tool_call" && data.item.tool_call) {
        pushTrace("tool_call", `调用工具 ${data.item.tool_call.name}`);
      } else if (data.item.kind === "tool_result" && data.item.tool_result) {
        pushTrace("tool_result", `工具返回 ${data.item.tool_result.name} (${data.item.tool_result.is_error ? "失败" : "成功"})`);
      } else if (data.item.kind === "message" && data.item.message) {
        const who = data.item.message.role === "user" ? "用户消息" : "助手落盘";
        pushTrace("item_added", `${who} (${(data.item.message.text || "").length} 字)`);
        if (data.item.message.role === "assistant" && currentStatus === "running") {
          setPhase("回复已生成，等待引擎收尾…");
        }
      } else if (data.item.kind === "error" && data.item.error) {
        pushTrace("error", `错误: ${data.item.error.message}`);
      }
    }
    if (data.type === "approval_requested" && data.approval) {
      pendingApprovals.set(data.approval.id, data.approval);
      renderApprovals();
      setPhase("等待审批高危操作…");
      pushTrace("approval", `请求审批: ${data.approval.tool_name}`);
    }
    if (data.type === "approval_resolved" && data.approval) {
      pendingApprovals.delete(data.approval.id);
      renderApprovals();
      if (currentStatus === "running") setPhase("已响应审批，继续执行…");
      pushTrace("approval", `审批结果: ${data.approved ? "允许" : "拒绝"}`);
    }
    if (data.type === "execution_changed") {
      activeMCPServers = Array.isArray(data.mcp_servers) ? data.mcp_servers.map((s) => ({ ...s })) : [];
      loadConversations();
      notifySessionState();
    }
    if (data.type === "mcp_updated") {
      activeMCPServers = Array.isArray(data.mcp_servers) ? data.mcp_servers.map((s) => ({ ...s })) : [];
      pushTrace("mcp", `已更新 MCP 工具发现 (${activeMCPServers.length} 个服务)`);
      notifySessionState();
    }
    if (data.type === "turn_finished") {
      activeTurnId = "";
      activeTurnCompacting = false;
      if (data.turn) {
        trajectory.recordTurn(data.turn);
        renderTurnActions(data.turn);
      }
      if (Array.isArray(data.mcp_servers)) {
        activeMCPServers = data.mcp_servers.map((s) => ({ ...s }));
      } else {
        activeMCPServers = activeMCPServers.map((s) => ({ ...s, live: false }));
      }
      for (const draft of $("timeline").querySelectorAll("[data-draft]")) draft.remove();
      $("conversation").scrollTop = $("conversation").scrollHeight;
      pendingApprovals.clear();
      renderApprovals();
      const statusText = turnStatusLabel(data.turn?.status || (data.error ? "failed" : "completed"));
      pushTrace("turn_finished", `轮次结束 · ${statusText}${data.error ? ` (${data.error})` : ""}`);
      loadConversations();
      notifySessionState();
    }
  };
  socket.onclose = () => {
    if (socket !== ws || activeConvId !== convId) return;
    ws = null;
    scheduleReconnect(convId, 1200);
  };
}

async function selectConversation(convId) {
  reviewedChatTurnID = "";
  if (activeConvId !== convId) {
    trajectory.reset();
    contextBudget = undefined;
    if (activeConvId) {
      const input = $("promptInput");
      if (input.value) conversationDrafts.set(activeConvId, input.value);
      else conversationDrafts.delete(activeConvId);
      input.value = conversationDrafts.get(convId) || "";
    }
  }
  activeConvId = convId;
  renderAttachmentDraft();
  activeSessionId = "";
  activeTurns = [];
  activeTurnId = "";
  activeTurnCompacting = false;
  activePendingInputs = [];
  queueSynced = false;
  activeMCPServers = [];
  runTrace = [];
  if (narrow.matches) setRail(false);
  $("timeline").replaceChildren();
  pendingApprovals.clear();
  renderApprovals();
  setStatus("连接中…");
  if (convId) connectWS(convId);
  else {
    teardownWS();
    $("crumb").textContent = "新对话";
    conversationModelTarget = null;
    conversationHarnessID = "builtin";
    window.auraUpdateComposerModel?.();
    setStatus("idle");
  }
  await loadConversations();
}

async function loadConversations() {
  const reqSeq = ++convListReqSeq;
  const data = await api("/api/v1/conversations");
  if (reqSeq !== convListReqSeq) return data.conversations || [];
  $("composer").dataset.harness = data.conversations?.find(c => c.id === activeConvId)?.harness_id || "builtin";
  notifySessionState();
  const list = $("history");
  renderConversationRows(list, data.conversations || []);
  (data.conversations || []).forEach(c => {
    if (c.id === activeConvId) {
      $("crumb").textContent = c.title;
      conversationModelTarget = c.model_target || null;
      conversationEffortChoices = c.effort_choices || [];
      conversationHarnessID = c.harness_id || "builtin";
      window.auraUpdateComposerModel?.();
    }
  });
  return data.conversations || [];
}

function splitPathDisplay(path) {
  const clean = String(path || "");
  const isDir = clean.endsWith("/");
  const trimmed = isDir ? clean.slice(0, -1) : clean;
  const idx = trimmed.lastIndexOf("/");
  if (idx < 0) return { name: clean, dir: "" };
  return {
    name: trimmed.slice(idx + 1) + (isDir ? "/" : ""),
    dir: trimmed.slice(0, idx),
  };
}

function describeGitStatus(raw) {
  const s = String(raw || "").trim();
  if (s === "??") return { code: "U", cls: "is-u", label: "未跟踪新文件（尚未 git add）", group: "untracked" };
  if (s.includes("D")) return { code: "D", cls: "is-d", label: "已删除", group: "modified" };
  if (s.includes("R")) return { code: "R", cls: "is-r", label: "重命名", group: "modified" };
  if (s.includes("A")) return { code: "A", cls: "is-a", label: "已暂存新文件", group: "untracked" };
  return { code: "M", cls: "is-m", label: "已修改", group: "modified" };
}

function renderGitStatSpan(el, f) {
  el.replaceChildren();
  if (f.is_dir || String(f.path || "").endsWith("/")) {
    const s = document.createElement("span");
    s.className = "stat-bin";
    s.textContent = "目录";
    el.appendChild(s);
    return;
  }
  if (f.binary) {
    const s = document.createElement("span");
    s.className = "stat-bin";
    s.textContent = "二进制";
    el.appendChild(s);
    return;
  }
  if (f.additions > 0) {
    const add = document.createElement("span");
    add.className = "stat-add";
    add.textContent = `+${f.additions}`;
    el.appendChild(add);
  }
  if (f.deletions > 0) {
    const del = document.createElement("span");
    del.className = "stat-del";
    del.textContent = `-${f.deletions}`;
    el.appendChild(del);
  }
  if (!f.additions && !f.deletions) {
    const zero = document.createElement("span");
    zero.className = "stat-bin";
    zero.textContent = "0";
    el.appendChild(zero);
  }
}

function renderGitFileList() {
  const modifiedFiles = gitFiles.filter((f) => describeGitStatus(f.status).group === "modified");
  const untrackedFiles = gitFiles.filter((f) => describeGitStatus(f.status).group === "untracked");
  $("gitCountM").textContent = String(modifiedFiles.length);
  $("gitCountU").textContent = String(untrackedFiles.length);
  $("gitCountAll").textContent = String(gitFiles.length);

  if (gitFilter === "modified" && modifiedFiles.length === 0 && gitFiles.length > 0) {
    gitFilter = "all";
  }

  document.querySelectorAll("[data-git-filter]").forEach((btn) => {
    const active = btn.dataset.gitFilter === gitFilter;
    btn.classList.toggle("is-active", active);
    btn.setAttribute("aria-selected", String(active));
  });

  const visible =
    gitFilter === "modified" ? modifiedFiles :
    gitFilter === "untracked" ? untrackedFiles :
    gitFiles;

  const summary = $("gitSummaryBar");
  summary.replaceChildren();
  if (gitFiles.length === 0) {
    summary.textContent = "工作区干净，没有未提交的变更。";
  } else {
    let totalAdd = 0;
    let totalDel = 0;
    for (const f of visible) {
      totalAdd += f.additions || 0;
      totalDel += f.deletions || 0;
    }
    const labelMap = { modified: "已修改文件", untracked: "新增文件", all: "变更文件" };
    summary.append(document.createTextNode(`${visible.length} 个${labelMap[gitFilter] || "变更文件"}`));
    if (totalAdd > 0) {
      const s = document.createElement("span");
      s.className = "stat-add";
      s.textContent = `+${totalAdd}`;
      summary.appendChild(s);
    }
    if (totalDel > 0) {
      const s = document.createElement("span");
      s.className = "stat-del";
      s.textContent = `-${totalDel}`;
      summary.appendChild(s);
    }
  }

  const listEl = $("gitFileList");
  listEl.replaceChildren();
  $("gitCommitSection").hidden = gitFiles.length === 0;

  if (visible.length === 0) {
    if (gitFiles.length > 0) {
      const empty = document.createElement("div");
      empty.className = "git-empty-box";
      empty.textContent = gitFilter === "modified" ? "当前没有已修改文件，可切换到「新增」或「全部」查看。" : "该分类下暂无文件。";
      listEl.appendChild(empty);
    }
    return;
  }

  visible.forEach((f) => {
    const st = describeGitStatus(f.status);
    const { name, dir } = splitPathDisplay(f.path);
    const row = document.createElement("div");
    row.className = "git-file-row";

    const mainBtn = document.createElement("button");
    mainBtn.type = "button";
    mainBtn.className = "git-file-main";
    mainBtn.title = `${st.label} · ${f.path}`;

    const badge = document.createElement("span");
    badge.className = `git-badge ${st.cls}`;
    badge.textContent = st.code;

    const info = document.createElement("div");
    info.className = "git-file-info";
    const nameEl = document.createElement("div");
    nameEl.className = "git-file-name";
    nameEl.textContent = name;
    info.appendChild(nameEl);
    if (dir) {
      const dirEl = document.createElement("div");
      dirEl.className = "git-file-dir";
      dirEl.textContent = dir;
      info.appendChild(dirEl);
    }

    const stat = document.createElement("span");
    stat.className = "git-stat";
    renderGitStatSpan(stat, f);

    const chev = document.createElement("span");
    chev.className = "git-chevron";
    chev.textContent = "›";

    mainBtn.append(badge, info, stat, chev);
    mainBtn.onclick = () => openGitFileDiff(f);

    const moreBtn = document.createElement("button");
    moreBtn.type = "button";
    moreBtn.className = "git-row-more";
    moreBtn.textContent = "⋯";
    moreBtn.title = "复制路径与更多操作";
    moreBtn.setAttribute("aria-label", `更多操作: ${name}`);
    moreBtn.setAttribute("aria-haspopup", "menu");
    moreBtn.setAttribute("aria-expanded", "false");
    moreBtn.onclick = (e) => {
      e.stopPropagation();
      toggleGitActionMenu(moreBtn, f);
    };

    row.append(mainBtn, moreBtn);
    listEl.appendChild(row);
  });
}

function showGitToast(msg) {
  const el = $("gitToast");
  if (!el) return;
  el.textContent = msg;
  el.hidden = false;
  if (gitToastTimer !== null) clearTimeout(gitToastTimer);
  gitToastTimer = setTimeout(() => {
    el.hidden = true;
    gitToastTimer = null;
  }, 1800);
}

function buildAbsolutePath(relPath) {
  if (!gitWorkspaceRoot) return relPath;
  const root = gitWorkspaceRoot.replace(/\/+$/, "");
  const clean = String(relPath || "").replace(/^\/+/, "");
  return `${root}/${clean}`;
}

function shellQuoteJS(val) {
  return `'${String(val).replace(/'/g, "'\\''")}'`;
}

async function copyClipboardWithToast(text, label) {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    showGitToast(`已复制${label} ✓`);
  } catch {
    showGitToast("复制失败（请检查剪贴板权限）");
  }
}

function closeGitActionMenu() {
  const menu = $("gitActionMenu");
  if (menu) menu.hidden = true;
  if (gitActionMenuAnchor) {
    gitActionMenuAnchor.setAttribute("aria-expanded", "false");
    gitActionMenuAnchor = null;
  }
}

function insertFileMentionIntoPrompt(relPath) {
  const input = $("promptInput");
  if (!input) return;
  const mention = `\`${relPath}\` `;
  const start = input.selectionStart ?? input.value.length;
  const end = input.selectionEnd ?? input.value.length;
  const before = input.value.slice(0, start);
  const after = input.value.slice(end);
  const spacer = before && !/\s$/.test(before) ? " " : "";
  input.value = before + spacer + mention + after;
  const caret = (before + spacer + mention).length;
  input.focus();
  input.setSelectionRange(caret, caret);
  showGitToast("已引用到输入框 ✓");
}

function toggleGitActionMenu(anchorBtn, file) {
  const menu = $("gitActionMenu");
  if (!menu || !file) return;
  if (!menu.hidden && gitActionMenuAnchor === anchorBtn) {
    closeGitActionMenu();
    return;
  }
  closeGitActionMenu();

  const relPath = file.path;
  const absPath = (selectedDiffSnap && selectedDiffSnap.path === relPath && selectedDiffSnap.absolute_path)
    ? selectedDiffSnap.absolute_path
    : buildAbsolutePath(relPath);
  const { name } = splitPathDisplay(relPath);
  const isUntracked = String(file.status || "").trim() === "??";
  const gitCmd = isUntracked
    ? `git add -- ${shellQuoteJS(relPath)}`
    : `git diff -- ${shellQuoteJS(relPath)}`;

  menu.replaceChildren();
  const head = document.createElement("div");
  head.className = "git-menu-head";
  head.textContent = relPath;
  head.title = absPath;
  menu.appendChild(head);

  const addItem = (label, hint, onClick) => {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "git-menu-item";
    btn.setAttribute("role", "menuitem");
    const span = document.createElement("span");
    span.textContent = label;
    btn.appendChild(span);
    if (hint) {
      const sm = document.createElement("small");
      sm.textContent = hint;
      btn.appendChild(sm);
    }
    btn.onclick = async () => {
      closeGitActionMenu();
      await onClick();
    };
    menu.appendChild(btn);
  };

  const addSep = () => {
    const sep = document.createElement("div");
    sep.className = "git-menu-sep";
    menu.appendChild(sep);
  };

  addItem("复制相对路径", relPath, () => copyClipboardWithToast(relPath, "相对路径"));
  addItem("复制绝对路径", absPath, () => copyClipboardWithToast(absPath, "绝对路径"));
  addItem("复制文件名", name, () => copyClipboardWithToast(name, "文件名"));
  addSep();
  addItem("引用到对话输入框", "`path`", () => insertFileMentionIntoPrompt(relPath));
  if (!String(relPath).endsWith("/") && !file.binary) {
    addItem("复制本文件 Diff", "", async () => {
      try {
        let diffText = selectedDiffSnap && selectedDiffSnap.path === relPath ? selectedDiffSnap.diff : "";
        if (!diffText) {
          const snap = await api(`/api/v1/git/diff?path=${encodeURIComponent(relPath)}`);
          diffText = snap.diff || "";
        }
        if (!diffText) {
          showGitToast("该文件暂无文本 Diff");
          return;
        }
        await copyClipboardWithToast(diffText, "文件 Diff");
      } catch (e) {
        showGitToast("获取 Diff 失败: " + e.message);
      }
    });
  }
  addItem(isUntracked ? "复制 git add 命令" : "复制 git diff 命令", "", () =>
    copyClipboardWithToast(gitCmd, " Git 命令")
  );

  menu.hidden = false;
  gitActionMenuAnchor = anchorBtn;
  anchorBtn.setAttribute("aria-expanded", "true");

  const rect = anchorBtn.getBoundingClientRect();
  const menuRect = menu.getBoundingClientRect();
  const left = Math.max(8, Math.min(rect.right - menuRect.width, window.innerWidth - menuRect.width - 8));
  let top = rect.bottom + 6;
  if (top + menuRect.height > window.innerHeight - 8) {
    top = Math.max(8, rect.top - menuRect.height - 6);
  }
  menu.style.left = `${left}px`;
  menu.style.top = `${top}px`;
}

function parseUnifiedDiffHunks(rawDiff) {
  const hunks = [];
  const lines = String(rawDiff || "").replace(/\r\n?/g, "\n").split("\n");
  let cur = null;
  let oldLn = 0;
  let newLn = 0;

  for (const line of lines) {
    if (line.startsWith("@@")) {
      const m = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@\s*(.*)$/.exec(line);
      if (m) {
        oldLn = parseInt(m[1], 10);
        const oldCount = m[2] !== undefined ? parseInt(m[2], 10) : 1;
        newLn = parseInt(m[3], 10);
        const newCount = m[4] !== undefined ? parseInt(m[4], 10) : 1;
        cur = {
          oldStart: oldLn,
          oldCount,
          newStart: newLn,
          newCount,
          context: (m[5] || "").trim(),
          rows: [],
        };
        hunks.push(cur);
      }
      continue;
    }
    if (!cur) continue;
    if (line.startsWith("\\ No newline at end of file")) continue;
    if (line.startsWith("+") && !line.startsWith("+++")) {
      cur.rows.push({ kind: "add", oldLn: "", newLn: newLn++, text: line.slice(1) });
    } else if (line.startsWith("-") && !line.startsWith("---")) {
      cur.rows.push({ kind: "del", oldLn: oldLn++, newLn: "", text: line.slice(1) });
    } else if (line.startsWith(" ")) {
      cur.rows.push({ kind: "ctx", oldLn: oldLn++, newLn: newLn++, text: line.slice(1) });
    }
  }
  return hunks;
}

function appendInlineHighlighted(td, text, start, end, markClass) {
  if (start >= end) {
    td.textContent = text;
    return;
  }
  if (start > 0) td.appendChild(document.createTextNode(text.slice(0, start)));
  const mark = document.createElement("mark");
  mark.className = markClass;
  mark.textContent = text.slice(start, end);
  td.appendChild(mark);
  if (end < text.length) td.appendChild(document.createTextNode(text.slice(end)));
}

function computeLineDiffRanges(a, b) {
  let prefix = 0;
  const maxPrefix = Math.min(a.length, b.length);
  while (prefix < maxPrefix && a[prefix] === b[prefix]) prefix++;
  let suffix = 0;
  const maxSuffix = Math.min(a.length - prefix, b.length - prefix);
  while (suffix < maxSuffix && a[a.length - 1 - suffix] === b[b.length - 1 - suffix]) suffix++;
  const aEnd = a.length - suffix;
  const bEnd = b.length - suffix;
  // 若几乎整行都变了，不加局部 mark，保持整行柔和底色更干净。
  if (prefix === 0 && suffix === 0) return null;
  return { aStart: prefix, aEnd, bStart: prefix, bEnd };
}

function renderDiffHunks(container, snap) {
  container.replaceChildren();
  if (snap.is_dir) {
    const box = document.createElement("div");
    box.className = "git-empty-box";
    box.textContent = "这是一个未跟踪的新增目录，可在工作区查看其中文件或 git add 后按文件审查。";
    container.appendChild(box);
    return;
  }
  if (snap.binary) {
    const box = document.createElement("div");
    box.className = "git-empty-box";
    box.textContent = "二进制文件（如图片或编译产物），不支持文本 Diff 展示。";
    container.appendChild(box);
    return;
  }
  const hunks = parseUnifiedDiffHunks(snap.diff);
  if (hunks.length === 0) {
    const box = document.createElement("div");
    box.className = "git-empty-box";
    box.textContent = "该文件没有可显示的文本行差异（可能仅变更了权限或空文件）。";
    container.appendChild(box);
    return;
  }

  hunks.forEach((hunk) => {
    // 为相邻成对的 del/add 块计算行内差异区间，一眼定位具体改了哪几个字。
    const highlights = new Map();
    let idx = 0;
    while (idx < hunk.rows.length) {
      if (hunk.rows[idx].kind !== "del") { idx++; continue; }
      const delStart = idx;
      while (idx < hunk.rows.length && hunk.rows[idx].kind === "del") idx++;
      const addStart = idx;
      while (idx < hunk.rows.length && hunk.rows[idx].kind === "add") idx++;
      const delLen = addStart - delStart;
      const addLen = idx - addStart;
      const pairs = Math.min(delLen, addLen);
      for (let p = 0; p < pairs; p++) {
        const range = computeLineDiffRanges(hunk.rows[delStart + p].text, hunk.rows[addStart + p].text);
        if (range) {
          highlights.set(delStart + p, { start: range.aStart, end: range.aEnd, cls: "diff-hl-del" });
          highlights.set(addStart + p, { start: range.bStart, end: range.bEnd, cls: "diff-hl-add" });
        }
      }
    }

    const card = document.createElement("div");
    card.className = "diff-hunk-card";

    const head = document.createElement("div");
    head.className = "diff-hunk-head";
    const rangeEl = document.createElement("span");
    rangeEl.className = "diff-hunk-range";
    const endLine = hunk.newStart + Math.max(hunk.newCount - 1, 0);
    rangeEl.textContent = hunk.newCount > 1 ? `第 ${hunk.newStart}–${endLine} 行` : `第 ${hunk.newStart} 行`;
    head.appendChild(rangeEl);
    if (hunk.context) {
      const ctxEl = document.createElement("span");
      ctxEl.className = "diff-hunk-ctx";
      ctxEl.textContent = hunk.context;
      ctxEl.title = hunk.context;
      head.appendChild(ctxEl);
    }

    const scroll = document.createElement("div");
    scroll.className = "diff-hunk-scroll";
    const table = document.createElement("table");
    table.className = "diff-table";
    const tbody = document.createElement("tbody");

    hunk.rows.forEach((r, rowIdx) => {
      const tr = document.createElement("tr");
      tr.className = "diff-line" + (r.kind === "add" ? " is-add" : r.kind === "del" ? " is-del" : "");

      const tdOld = document.createElement("td");
      tdOld.className = "diff-ln";
      tdOld.textContent = r.oldLn;

      const tdNew = document.createElement("td");
      tdNew.className = "diff-ln";
      tdNew.textContent = r.newLn;

      const tdSign = document.createElement("td");
      tdSign.className = "diff-sign";
      tdSign.textContent = r.kind === "add" ? "+" : r.kind === "del" ? "−" : " ";

      const tdCode = document.createElement("td");
      tdCode.className = "diff-code";
      const hl = highlights.get(rowIdx);
      if (hl) {
        appendInlineHighlighted(tdCode, r.text, hl.start, hl.end, hl.cls);
      } else {
        tdCode.textContent = r.text;
      }

      tr.append(tdOld, tdNew, tdSign, tdCode);
      tbody.appendChild(tr);
    });

    table.appendChild(tbody);
    scroll.appendChild(table);
    card.append(head, scroll);
    container.appendChild(card);
  });

  if (snap.truncated) {
    const note = document.createElement("div");
    note.className = "diff-truncated-note";
    note.textContent = "该文件 Diff 较长，仅展示前 32KB 片段。";
    container.appendChild(note);
  }
}

function showGitListView() {
  closeGitActionMenu();
  selectedDiffPath = "";
  selectedDiffSnap = null;
  $("gitFileDetail").hidden = true;
  $("gitListView").hidden = false;
}

async function openGitFileDiff(file) {
  closeGitActionMenu();
  selectedDiffPath = file.path;
  selectedDiffSnap = null;
  const st = describeGitStatus(file.status);
  const { name, dir } = splitPathDisplay(file.path);

  $("gitListView").hidden = true;
  $("gitFileDetail").hidden = false;
  $("gitDetailBadge").className = `git-badge ${st.cls}`;
  $("gitDetailBadge").textContent = st.code;
  $("gitDetailBadge").title = st.label;
  $("gitDetailName").textContent = name;
  $("gitDetailDir").textContent = dir || file.path;
  renderGitStatSpan($("gitDetailStat"), file);

  const body = $("gitFileDiffBody");
  body.replaceChildren();
  const loading = document.createElement("div");
  loading.className = "git-empty-box";
  loading.textContent = "正在加载 Diff…";
  body.appendChild(loading);

  try {
    const snap = await api(`/api/v1/git/diff?path=${encodeURIComponent(file.path)}`);
    if (selectedDiffPath !== file.path) return;
    selectedDiffSnap = snap;
    renderGitStatSpan($("gitDetailStat"), snap);
    renderDiffHunks(body, snap);
  } catch (e) {
    if (selectedDiffPath !== file.path) return;
    body.replaceChildren();
    const errBox = document.createElement("div");
    errBox.className = "git-empty-box";
    errBox.textContent = "加载文件 Diff 失败: " + e.message;
    body.appendChild(errBox);
  }
}

async function loadGitDiff() {
  try {
    const data = await api("/api/v1/git/status");
    lastReviewHash = data.review_hash || "";
    gitWorkspaceRoot = data.workspace_root || "";
    gitFiles = Array.isArray(data.files) ? data.files : [];
    lastReviewedFiles = gitFiles.map((f) => f.path);
    renderGitFileList();
    if (selectedDiffPath) {
      const stillExists = gitFiles.find((f) => f.path === selectedDiffPath);
      if (stillExists) {
        openGitFileDiff(stillExists);
      } else {
        showGitListView();
      }
    }
  } catch (e) {
    lastReviewHash = "";
    lastReviewedFiles = [];
    gitFiles = [];
    $("gitSummaryBar").textContent = "读取 Git 状态失败: " + e.message;
    $("gitFileList").replaceChildren();
  }
}

function applyInspectorWidth(widthPx, persist = false) {
  const el = $("diffView");
  if (!widthPx || widthPx <= 0) {
    el.style.removeProperty("--inspector-w");
    el.style.removeProperty("width");
    if (persist) {
      inspectorWidth = 0;
      localStorage.removeItem("aura_inspector_width");
    }
    return;
  }
  const maxW = Math.max(360, Math.floor(window.innerWidth * 0.85));
  const clamped = Math.max(280, Math.min(Math.round(widthPx), maxW));
  el.style.setProperty("--inspector-w", `${clamped}px`);
  el.style.width = `${clamped}px`;
  if (persist) {
    inspectorWidth = clamped;
    localStorage.setItem("aura_inspector_width", String(clamped));
  }
}

function initInspectorResize() {
  if (inspectorWidth > 0) applyInspectorWidth(inspectorWidth, false);
  const handle = $("inspectorResize");
  if (!handle) return;
  let dragging = false;
  let activePointerId = null;
  let rightEdge = 0;
  let lastClientX = null;

  const stopDrag = (persist = true) => {
    if (!dragging) return;
    dragging = false;
    document.body.classList.remove("is-resizing");
    window.removeEventListener("pointermove", onMove);
    window.removeEventListener("pointerup", onUp);
    window.removeEventListener("pointercancel", onUp);
    window.removeEventListener("mouseup", onUp);
    window.removeEventListener("blur", onBlur);
    if (activePointerId !== null) {
      try {
        if (handle.hasPointerCapture(activePointerId)) handle.releasePointerCapture(activePointerId);
      } catch {}
      activePointerId = null;
    }
    if (persist && lastClientX !== null) {
      applyInspectorWidth(rightEdge - lastClientX, true);
    }
    lastClientX = null;
  };

  const onMove = (e) => {
    if (!dragging) return;
    // 若鼠标按键已松开（例如在窗口外释放漏掉了 pointerup），立即退出拖拽模式。
    if (e.pointerType === "mouse" && (e.buttons & 1) === 0) {
      stopDrag(true);
      return;
    }
    lastClientX = e.clientX;
    applyInspectorWidth(rightEdge - e.clientX, false);
  };

  const onUp = (e) => {
    if (typeof e?.clientX === "number") lastClientX = e.clientX;
    stopDrag(true);
  };

  const onBlur = () => stopDrag(true);

  handle.addEventListener("pointerdown", (e) => {
    if (narrow.matches || e.button !== 0) return;
    dragging = true;
    activePointerId = e.pointerId;
    rightEdge = $("diffView").getBoundingClientRect().right;
    lastClientX = e.clientX;
    try { handle.setPointerCapture(e.pointerId); } catch {}
    document.body.classList.add("is-resizing");
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onUp);
    window.addEventListener("mouseup", onUp);
    window.addEventListener("blur", onBlur);
    e.preventDefault();
  });

  handle.addEventListener("lostpointercapture", () => stopDrag(true));
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && dragging) stopDrag(true);
  });
  handle.addEventListener("dblclick", () => {
    stopDrag(false);
    applyInspectorWidth(0, true);
  });
}
initInspectorResize();

function switchTab(tab) {
  closeGitActionMenu();
  const returnTo = reviewedChatTurnID;
  reviewedChatTurnID = "";
  inspectorTab = tab === "diff" || tab === "runs" ? tab : "";
  const open = inspectorTab !== "";
  $("diffView").hidden = !open;
  $("runsPane").hidden = inspectorTab !== "runs";
  $("diffPane").hidden = inspectorTab !== "diff";
  $("tabRuns").setAttribute("aria-expanded", String(inspectorTab === "runs"));
  $("tabDiff").setAttribute("aria-expanded", String(inspectorTab === "diff"));
  $("inspectorTabRuns").setAttribute("aria-selected", String(inspectorTab === "runs"));
  $("inspectorTabDiff").setAttribute("aria-selected", String(inspectorTab === "diff"));
  if (inspectorTab === "diff") loadGitDiff();
  if (inspectorTab === "runs") renderRunInspector();
  if (!open && returnTo) $("chat-turn-" + returnTo)?.querySelector(".turn-record")?.focus();
}

async function copyTextWithFeedback(btn, text) {
  if (!text) return;
  const orig = btn.textContent;
  try {
    await navigator.clipboard.writeText(text);
    btn.textContent = "已复制 ✓";
  } catch {
    btn.textContent = "复制失败";
  }
  setTimeout(() => { btn.textContent = orig; }, 1400);
}

async function createConversation(harnessID = "builtin", modelTarget = null) {
  const conv = await api("/api/v1/conversations", { method: "POST", body: JSON.stringify({ harness_id: harnessID, model_target: modelTarget }) });
  await selectConversation(conv.id);
  switchTab("chat");
  return conv.id;
}

const effortTrigger = $("effortTrigger");
const effortPopover = $("effortPopover");
const effortRange = $("effortRange");
let effortChoices = [];
let effortPreference = localStorage.getItem("aura_reasoning_effort") ?? "low";
let effortQuery = null;
function selectedEffortChoice() {
  return effortChoices.find(c => c.value === effortPreference || c.aliases?.includes(effortPreference));
}

function renderEffort() {
  const choice = selectedEffortChoice();
  const index = effortChoices.indexOf(choice);
  const label = choice?.label || (effortChoices.length === 1 ? effortChoices[0].label : "默认");
  effortTrigger.textContent = label;
  $("effortLabel").textContent = label;
  effortRange.max = String(Math.max(0, effortChoices.length - 1));
  effortRange.value = String(index < 0 ? Math.floor(effortChoices.length / 2) : index);
  effortRange.setAttribute("aria-valuetext", label);
  effortPopover.classList.toggle("effort-default", !choice);
  const fraction = index < 0 ? 0 : index / Math.max(1, effortChoices.length - 1);
  effortPopover.style.setProperty("--effort-fill", (fraction * 100) + "%");
}

function setEffortChoices(choices) {
  effortChoices = choices;
  $("effortTicks").replaceChildren(...choices.map(() => document.createElement("i")));
  effortTrigger.disabled = choices.length < 2;
  if (effortTrigger.disabled && effortPopover.matches(":popover-open")) effortPopover.hidePopover();
  renderEffort();
}

async function updateEffortModel(protocol, model, name, negotiatedChoices) {
  $("effortModel").textContent = name;
  if (negotiatedChoices) {
    effortQuery = null;
    setEffortChoices(negotiatedChoices);
    return;
  }
  const query = new URLSearchParams({ protocol, model }).toString();
  if (effortQuery === query) return;
  effortQuery = query;
  setEffortChoices([]);
  if (!model) return;
  try {
    const choices = await api("/api/v1/models/efforts?" + query);
    if (effortQuery !== query) return;
    setEffortChoices(choices);
  } catch (error) {
    if (effortQuery !== query) return;
    effortQuery = null;
    effortTrigger.disabled = true;
    effortTrigger.textContent = "强度暂不可用";
    console.warn("load reasoning efforts failed:", error.message);
  }
}

function selectEffort(value) {
  effortPreference = value;
  localStorage.setItem("aura_reasoning_effort", value);
  renderEffort();
}
effortRange.oninput = () => selectEffort(effortChoices[Number(effortRange.value)].value);
effortRange.onclick = effortRange.oninput;
$("effortReset").onclick = () => { selectEffort(""); effortRange.focus(); };
$("effortModel").onclick = () => { effortPopover.hidePopover(); $("composeModelBtn").click(); };
function positionEffortPopover() {
  if (!effortPopover.matches(":popover-open")) return;
  const rect = effortTrigger.getBoundingClientRect();
  effortPopover.style.left = Math.max(8, Math.min(rect.left, innerWidth - effortPopover.offsetWidth - 8)) + "px";
  effortPopover.style.top = Math.max(8, rect.top - effortPopover.offsetHeight - 8) + "px";
}
effortPopover.addEventListener("keydown", event => {
  if (event.key !== "Escape") return;
  event.preventDefault();
  effortPopover.hidePopover();
  effortTrigger.focus({ preventScroll: true });
});
effortPopover.addEventListener("toggle", () => {
  if (effortPopover.matches(":popover-open")) {
    positionEffortPopover();
    effortRange.focus({ preventScroll: true });
  }
});
new ResizeObserver(positionEffortPopover).observe(effortPopover);
window.addEventListener("resize", positionEffortPopover);

async function submit(mode) {
  const input = $("promptInput");
  const text = input.value.trim();
  const draftID = activeConvId;
  const files = attachmentDrafts.get(draftID) || [];
  if (!text && !files.length) return;
  const reasoningEffort = selectedEffortChoice()?.value || "";
  let convID = draftID;
  try {
    if (window.auraCheckDraftSkills && !await window.auraCheckDraftSkills()) return;
    if (activeConvId !== draftID || input.value.trim() !== text) return;
    if (!convID) {
      convID = await createConversation();
      if (files.length) {
        attachmentDrafts.delete(draftID);
        attachmentDrafts.set(convID, files);
        renderAttachmentDraft();
      }
    }
    const path = "/api/v1/conversations/" + encodeURIComponent(convID) + "/messages";
    if (files.length) {
      uploadingConversation = convID;
      renderAttachmentDraft();
      const form = new FormData();
      form.set("text", text);
      form.set("mode", mode);
      form.set("reasoning_effort", reasoningEffort);
      for (const file of files) form.append("files", file);
      const res = await fetch(path, {method:"POST", headers:{Authorization:"Bearer " + token}, body:form});
      if (res.status === 401) { authOverlay.style.display="flex"; throw Error("unauthorized"); }
      if (!res.ok) throw Error((await res.json()).error || "上传失败");
      const remaining = (attachmentDrafts.get(convID) || []).filter(file => !files.includes(file));
      if (remaining.length) attachmentDrafts.set(convID,remaining);
      else attachmentDrafts.delete(convID);
      renderAttachmentDraft();
    } else {
      await api(path, {method:"POST", body:JSON.stringify({text,mode,reasoning_effort:reasoningEffort})});
    }
    // 服务确认接收后再清空草稿，失败时保留用户输入
    if (activeConvId === convID && input.value.trim() === text) {
      input.value = "";
      if (typeof syncPromptHeight === "function") syncPromptHeight();
      input.dispatchEvent(new Event("input", { bubbles: true }));
    }
  } catch (e) {
    window.dispatchEvent(new CustomEvent("aura:submit-failed"));
    if (String(e.message) !== "unauthorized") alert("发送失败: " + e.message);
  } finally {
    uploadingConversation = null;
    renderAttachmentDraft();
  }
}

const narrow = matchMedia("(max-width: 760px)");
function setRail(open) {
  if (!open) closeConversationMenu();
  $("rail").hidden = !open;
  $("sidebar").setAttribute("aria-expanded", String(open));
  $("dismissSidebar").hidden = !open || !narrow.matches;
}
setRail(!narrow.matches);
narrow.addEventListener("change", () => setRail(!narrow.matches));
$("sidebar").onclick = () => setRail($("rail").hidden);
$("dismissSidebar").onclick = () => setRail(false);
$("project").onclick = () => {
  $("history").hidden = !$("history").hidden;
  $("project").setAttribute("aria-expanded", String(!$("history").hidden));
};
function filterHistory() {
  $("matches").replaceChildren();
  for (const row of $("history").querySelectorAll(".hist")) {
    if (!row.textContent.toLowerCase().includes($("filter").value.toLowerCase())) continue;
    const match = document.createElement("button");
    match.textContent = row.textContent;
    match.onclick = () => { $("dialog").close(); row.click(); };
    $("matches").appendChild(match);
  }
}
$("find").onclick = () => { $("filter").value = ""; filterHistory(); $("dialog").showModal(); };
$("filter").oninput = filterHistory;
$("ideas").onclick = () => {
  const rect = $("ideas").getBoundingClientRect();
  $("examples").style.left = rect.left + "px";
  $("examples").style.bottom = (innerHeight - rect.top + 6) + "px";
};
for (const button of $("examples").children) {
  button.onclick = () => {
    $("promptInput").value = button.dataset.prompt;
    $("examples").hidePopover();
    $("promptInput").focus();
  };
}
$("timeline").addEventListener("click", (e) => {
  const btn = e.target.closest(".md-copy-btn");
  if (!btn) return;
  const codeEl = btn.closest(".md-code")?.querySelector("pre code");
  if (codeEl) copyTextWithFeedback(btn, codeEl.textContent || "");
});
$("tabChat").onclick = () => switchTab("chat");
$("tabRuns").onclick = () => switchTab(inspectorTab === "runs" ? "chat" : "runs");
$("tabDiff").onclick = () => switchTab(inspectorTab === "diff" ? "chat" : "diff");
$("inspectorTabRuns").onclick = () => switchTab("runs");
$("inspectorTabDiff").onclick = () => switchTab("diff");
$("hostStatusBtn").onclick = () => switchTab(inspectorTab === "runs" ? "chat" : "runs");
$("openRunsInline").onclick = () => switchTab("runs");
$("runDiagnostics").ontoggle = renderRunDiagnostics;
$("copyLogPathBtn").onclick = () => copyTextWithFeedback($("copyLogPathBtn"), getLogPath());
$("copyTailCmdBtn").onclick = () => {
  const path = getLogPath();
  if (path) copyTextWithFeedback($("copyTailCmdBtn"), `tail -f ${path}`);
};
$("refreshDiffBtn").onclick = loadGitDiff;
$("gitBackBtn").onclick = showGitListView;
$("gitDetailMoreBtn").onclick = (e) => {
  e.stopPropagation();
  const file = gitFiles.find((f) => f.path === selectedDiffPath) || (selectedDiffPath ? { path: selectedDiffPath, status: "M" } : null);
  if (file) toggleGitActionMenu($("gitDetailMoreBtn"), file);
};
document.addEventListener("pointerdown", (e) => {
  const menu = $("gitActionMenu");
  if (!menu || menu.hidden) return;
  if (menu.contains(e.target) || (gitActionMenuAnchor && gitActionMenuAnchor.contains(e.target))) return;
  closeGitActionMenu();
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") closeGitActionMenu();
});
document.querySelectorAll("[data-git-filter]").forEach((btn) => {
  btn.onclick = () => {
    gitFilter = btn.dataset.gitFilter || "modified";
    renderGitFileList();
  };
});
$("commitBtn").onclick = async () => {
  const msg = $("commitMsgInput").value.trim();
  if (!msg || !lastReviewHash || lastReviewedFiles.length === 0) {
    $("commitResult").textContent = "请先刷新 Diff 并填写 Commit Message。";
    return;
  }
  try {
    const res = await api("/api/v1/git/commit", {
      method: "POST",
      body: JSON.stringify({ message: msg, review_hash: lastReviewHash, files: lastReviewedFiles }),
    });
    $("commitMsgInput").value = "";
    $("commitResult").textContent = "✓ 提交成功（仅包含已审阅文件）: " + res.output;
    loadGitDiff();
  } catch (e) {
    $("commitResult").textContent = "✖ 提交失败（工作区可能已变化，请刷新 Diff）: " + e.message;
  }
};
let sending = false;
$("composer").onsubmit = async (event) => {
  event.preventDefault();
  if (sending) return;
  sending = true;
  $("sendBtn").disabled = true;
  try {
    await submit($("mode").hidden ? "normal" : $("mode").value);
  } finally {
    sending = false;
    $("sendBtn").disabled = false;
  }
};
$("stopBtn").onclick = async () => {
  if (activeConvId) await api(`/api/v1/conversations/${encodeURIComponent(activeConvId)}/interrupt`, { method: "POST" });
};
const coarsePointerQuery = matchMedia("(pointer: coarse)");
function syncComposerPointerHints() {
  const input = $("promptInput");
  const sendBtn = $("sendBtn");
  const coarse = matchMedia("(pointer: coarse)").matches;
  if (coarse) {
    input.setAttribute("enterkeyhint", "enter");
    sendBtn.title = "发送消息";
  } else {
    input.removeAttribute("enterkeyhint");
    sendBtn.title = "发送消息（Return）";
  }
}
function syncPromptHeight() {
  const input = $("promptInput");
  if (!input) return;
  input.style.height = "auto";
  const maxHeight = Math.max(88, Math.min(180, Math.floor((window.visualViewport?.height || window.innerHeight) * 0.28)));
  input.style.height = Math.min(input.scrollHeight, maxHeight) + "px";
}
syncComposerPointerHints();
syncPromptHeight();
coarsePointerQuery.addEventListener("change", syncComposerPointerHints);
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) syncComposerPointerHints();
});
if (window.visualViewport) {
  window.visualViewport.addEventListener("resize", () => {
    syncPromptHeight();
    if (document.activeElement === $("promptInput")) {
      $("composer").scrollIntoView({ block: "nearest" });
    }
  });
}
$("promptInput").addEventListener("input", syncPromptHeight);
$("promptInput").addEventListener("keydown", (e) => {
  if (e.defaultPrevented) return;
  if (e.isComposing || e.keyCode === 229) return;
  if (e.key !== "Enter") return;
  if (matchMedia("(pointer: coarse)").matches) return;
  if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return;
  e.preventDefault();
  $("composer").requestSubmit();
});
$("saveTokenBtn").onclick = () => {
  token = $("tokenInput").value.trim();
  localStorage.setItem("aura_token", token);
  authOverlay.style.display = "none";
  boot();
};

async function boot() {
  try {
    const list = await loadConversations();
    if (list.length > 0) await selectConversation(list[0].id);
    if (typeof window.auraRefreshModelHub === "function") window.auraRefreshModelHub();
  } catch (e) {
    if (String(e.message) !== "unauthorized") console.error(e);
  }
}
boot();
