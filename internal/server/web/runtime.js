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
let conversationRows = [];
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
let bootReady = false;
const sendingDrafts = new Map();
let selectionVersion = 0;
const conversationDrafts = new Map();
let draftTimer;

function newClientRequestID() {
  if (globalThis.crypto?.randomUUID) return "req_" + crypto.randomUUID();
  return "req_" + Date.now().toString(36) + "_" + Math.random().toString(36).slice(2, 10);
}

function getComposerDraft(id) {
  if (!conversationDrafts.has(id)) {
    const draft = { text: "", files: [], missing: 0, requestId: "" };
    try {
      const saved = JSON.parse(sessionStorage.getItem("aura.draft." + id));
      draft.unconfirmed = saved?.unconfirmed === true;
      if (typeof saved?.text === "string") draft.text = saved.text;
      if (typeof saved?.requestId === "string") draft.requestId = saved.requestId;
      if (Number.isInteger(saved?.count) && saved.count > 0) draft.missing = saved.count;
    } catch { /* 存储受限时仍可在当前页面切换会话。 */ }
    conversationDrafts.set(id, draft);
  }
  return conversationDrafts.get(id);
}

// 仅保存文字、附件数、幂等请求标识和待核对标记，文件内容始终留在内存中。
function persistComposerDraft(id) {
  const draft = conversationDrafts.get(id);
  const key = "aura.draft." + id;
  try {
    if (!draft || (!draft.text && !draft.files.length && !draft.missing)) sessionStorage.removeItem(key);
    else sessionStorage.setItem(key, JSON.stringify({
      text: draft.text,
      count: draft.files.length + draft.missing,
      unconfirmed: draft.unconfirmed,
      requestId: draft.requestId || "",
    }));
  } catch {
    // 容量用尽时不要在刷新后恢复旧内容。
    try { sessionStorage.removeItem(key); } catch {}
  }
}

function saveComposerDraft(id, draft) {
  conversationDrafts.set(id, draft);
  persistComposerDraft(id);
}

function discardComposerDraft(id) {
  conversationDrafts.delete(id);
  persistComposerDraft(id);
}

function flushComposerDraft() {
  clearTimeout(draftTimer);
  if (bootReady) persistComposerDraft(activeConvId);
}

function syncSendButton() {
  const draft = getComposerDraft(activeConvId);
  const sending = sendingDrafts.has(activeConvId);
  const checking = draft.receipt === "checking";
  $("sendBtn").disabled = checking || sending || !bootReady || (activeConvId !== "" && !queueSynced) || draft.missing > 0;
  $("sendNotice").hidden = sending || !(draft.unconfirmed || draft.error || draft.receipt);
  $("checkReceipt").hidden = !draft.unconfirmed || !draft.requestId;
  $("checkReceipt").disabled = checking;
  if ($("sendNotice").hidden) return;
  let message = draft.error;
  if (checking) message = "正在核对发送结果…";
  else if (draft.receipt === "accepted") message = "已确认受理，无需重发。";
  else if (draft.receipt === "unseen") message = "暂未查到受理记录，可再次核对或重试原消息。";
  else if (draft.receipt === "failed") message = "暂时无法核对，请稍后再试。";
  else if (draft.unconfirmed) message = "发送结果未知，请先核对。";
  $("sendNoticeText").textContent = message;
}

let activePhase = "等待输入";
let activeTurnId = "";
let activeTurnCompacting = false;
let activeTurnStartedAt = 0;
let activePendingInputs = [];
let queueSynced = false;
let queuePaused = false;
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

let traceFrame = null;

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
  if (inspectorTab === "runs" && !traceFrame) {
    traceFrame = requestAnimationFrame(() => {
      traceFrame = null;
      if (inspectorTab !== "runs") return;
      renderRunInspector();
      renderRunDiagnostics();
    });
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
  if (phase === activePhase) return;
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
  syncSendButton();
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
  queuePaused,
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

const chatPane = $("conversation");
let lastBottom = 0;

function scrollToLatestIfFollowing() {
  if (!$("jumpLatest").hidden) return;
  const bottom = chatPane.scrollHeight - chatPane.clientHeight;
  // WebKit 可先更新滚动位置，下一帧才派发 scroll。此时也要尊重用户上滑。
  if (chatPane.scrollTop + 36 < Math.min(lastBottom, bottom)) {
    $("jumpLatest").hidden = false;
    return;
  }
  chatPane.scrollTop = bottom;
  lastBottom = bottom;
}

chatPane.addEventListener("scroll", () => {
  const bottom = chatPane.scrollHeight - chatPane.clientHeight;
  $("jumpLatest").hidden = bottom - chatPane.scrollTop <= 36;
  if ($("jumpLatest").hidden) lastBottom = bottom;
}, {passive: true});

$("jumpLatest").onclick = () => {
  lastBottom = 0;
  $("jumpLatest").hidden = true;
  scrollToLatestIfFollowing();
};

new ResizeObserver(scrollToLatestIfFollowing).observe(chatPane);

const INITIAL_HISTORY_TURNS = 20;
const HISTORY_PAGE_SIZE = 20;
let hasMoreHistory = false;
let totalTurnsCount = 0;
let oldestLoadedTurnID = "";
let loadedTurnsCount = 0;
let loadingOlderHistory = false;
let lastRenderedConvID = "";
const draftElMap = new Map();

const rawMarkdownMap = new WeakMap();
const renderedMarkdownMap = new WeakMap();
const pendingRenderFrames = new WeakMap();

function renderMarkdownInto(el, rawText, immediate = false) {
  const value = rawText || "";
  rawMarkdownMap.set(el, value);
  const paint = () => {
    pendingRenderFrames.delete(el);
    const latest = rawMarkdownMap.get(el) || "";
    if (renderedMarkdownMap.get(el) === latest) return;
    renderedMarkdownMap.set(el, latest);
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
      if (!el.isConnected) return;
      paint();
      if (el.classList.contains("thinking-body")) el.scrollTop = el.scrollHeight;
      scrollToLatestIfFollowing();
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

// 使用当轮持久化的身份，历史记录缺少引擎时不推测来源。
function getReplyAuthor(turn) {
  const name = ({builtin:"Aura",codex:"Codex","claude-code":"Claude Code",antigravity:"Antigravity"})[turn?.harness_id];
  // 外部适配器返回的可能是模型别名，网关还可以再次路由。
  const model = turn?.model && turn.harness_id !== "builtin" ? "选用 " + turn.model : turn?.model;
  return [name || turn?.harness_id || "助手", model, turn?.provider_name || turn?.provider_id].filter(Boolean).join(" · ");
}

function getChatTurn(turnID, container = $("timeline"), turnMap = null) {
  if (!turnID) return container;
  if (turnMap && turnMap.has(turnID)) return turnMap.get(turnID);
  const id = "chat-turn-" + turnID;
  let group = turnMap ? null : $(id);
  if (!group) {
    group = document.createElement("div");
    group.id = id;
    group.className = "chat-turn";
    container.append(group);
  }
  if (turnMap) turnMap.set(turnID, group);
  return group;
}

function renderTurnActions(turn, container = $("timeline"), turnMap = null) {
  if (!turn.turn_id || turn.status === "running") return;
  const group = getChatTurn(turn.turn_id, container, turnMap);
  const author = getReplyAuthor(turn);
  for (const msg of group.querySelectorAll(":scope > .msg.assistant")) msg.dataset.author = author;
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

function renderDelta(turnID, itemId, delta, deltaKind) {
  if (!itemId || !delta) return;
  const timeline = getChatTurn(turnID);
  let div = draftElMap.get(itemId);
  if (div && !div.isConnected) {
    draftElMap.delete(itemId);
    div = null;
  }
  if (!div) div = timeline.querySelector(`[data-item-id="${CSS.escape(itemId)}"]`);
  if (!div) {
    div = document.createElement("div");
    div.className = "msg assistant";
    div.dataset.author = getReplyAuthor(trajectory.turns.get(turnID)?.record);
    div.dataset.itemId = itemId;
    div.dataset.draft = "true";
    timeline.appendChild(div);
    draftElMap.set(itemId, div);
  } else if (!div.dataset.draft) {
    return;
  } else {
    draftElMap.set(itemId, div);
  }

  if (deltaKind === "reasoning") {
    const details = ensureThinkingBlock(div, true, true);
    const body = details.querySelector(":scope > .thinking-body");
    appendMarkdownDelta(body, delta);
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

function renderItem(item, container = $("timeline"), turnMap = null, bulk = false) {
  const timeline = getChatTurn(item.turn_id, container, turnMap);
  const existing = bulk ? null : (item.id ? (draftElMap.get(item.id) || timeline.querySelector(`[data-item-id="${CSS.escape(item.id)}"]`)) : null);
  const draftAnchor = bulk ? null : timeline.querySelector("[data-draft]");
  if (item.kind === "message" && item.message) {
    let div = existing;
    if (!div) {
      div = document.createElement("div");
      if (item.id) div.dataset.itemId = item.id;
    }
    const isUser = item.message.role === "user";
    div.className = "msg " + (isUser ? "user" : "assistant");
    if (bulk) {
      timeline.append(div);
    } else if (!existing || div.dataset.draft) {
      timeline.insertBefore(div, draftAnchor);
    }
    delete div.dataset.draft;
    if (item.id) draftElMap.delete(item.id);
    if (isUser) {
      div.textContent = item.message.text || "";
    } else {
      div.dataset.author = getReplyAuthor(trajectory.turns.get(item.turn_id)?.record);
      const prevThinking = bulk ? null : div.querySelector(":scope > .thinking");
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
    renderAttachments(div, activeConvId, item.message.attachments);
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
    if (bulk) timeline.append(details);
    else timeline.insertBefore(details, draftAnchor);
    if (!bulk && currentStatus === "running") setPhase(`正在执行工具 ${item.tool_call.name}…`);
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
    if (bulk) timeline.append(details);
    else timeline.insertBefore(details, draftAnchor);
    if (!bulk && currentStatus === "running") setPhase("正在汇总工具结果…");
  } else if (item.kind === "error" && item.error) {
    const div = document.createElement("div");
    div.className = "msg error";
    if (item.id) div.dataset.itemId = item.id;
    div.textContent = "Error: " + item.error.message;
    if (bulk) timeline.append(div);
    else timeline.insertBefore(div, draftAnchor);
  }
}

function buildHistoryLoaderEl(errText = "") {
  const wrap = document.createElement("div");
  wrap.id = "historyLoader";
  wrap.className = "history-loader";
  const button = document.createElement("button");
  button.type = "button";
  button.id = "loadOlderHistoryBtn";
  button.setAttribute("aria-label", "加载更早对话");
  button.disabled = loadingOlderHistory;
  button.textContent = loadingOlderHistory
    ? "正在加载更早对话…"
    : `加载更早对话（已显示 ${loadedTurnsCount} / ${totalTurnsCount} 轮）`;
  button.onclick = () => loadOlderHistory();
  wrap.append(button);
  if (errText) {
    const err = document.createElement("span");
    err.className = "history-loader-err";
    err.textContent = errText;
    wrap.append(err);
  }
  return wrap;
}

function syncHistoryLoader(errText = "") {
  const timeline = $("timeline");
  const existing = $("historyLoader");
  if (!hasMoreHistory) {
    existing?.remove();
    return;
  }
  if (!existing) {
    timeline.prepend(buildHistoryLoaderEl(errText));
    return;
  }
  // 原位更新按钮文本和禁用状态，避免新轮次开始时替换节点导致键盘焦点丢失。
  const button = existing.querySelector("#loadOlderHistoryBtn");
  if (button) {
    button.disabled = loadingOlderHistory;
    button.textContent = loadingOlderHistory
      ? "正在加载更早对话…"
      : `加载更早对话（已显示 ${loadedTurnsCount} / ${totalTurnsCount} 轮）`;
  }
  let err = existing.querySelector(".history-loader-err");
  if (errText) {
    if (!err) {
      err = document.createElement("span");
      err.className = "history-loader-err";
      existing.append(err);
    }
    err.textContent = errText;
  } else {
    err?.remove();
  }
}

function renderBatchIntoFragment(turns, items) {
  const frag = document.createDocumentFragment();
  const turnMap = new Map();
  for (const item of items || []) {
    renderItem(item, frag, turnMap, true);
  }
  for (const turn of turns || []) {
    renderTurnActions(turn, frag, turnMap);
  }
  return frag;
}

async function loadOlderHistory() {
  if (!activeConvId || !hasMoreHistory || !oldestLoadedTurnID || loadingOlderHistory) return;
  const convId = activeConvId;
  const beforeTurn = oldestLoadedTurnID;
  const gen = selectionVersion;
  loadingOlderHistory = true;
  syncHistoryLoader();
  try {
    const page = await api(
      `/api/v1/conversations/${encodeURIComponent(convId)}/history?before_turn=${encodeURIComponent(beforeTurn)}&limit=${HISTORY_PAGE_SIZE}`,
    );
    if (activeConvId !== convId || gen !== selectionVersion) return;
    const turns = page.turns || [];
    const items = page.items || [];
    const prevScrollHeight = chatPane.scrollHeight;
    const prevScrollTop = chatPane.scrollTop;
    trajectory.prepend(turns, items);
    const frag = renderBatchIntoFragment(turns, items);
    const loader = $("historyLoader");
    const timeline = $("timeline");
    if (loader && loader.parentNode === timeline) {
      timeline.insertBefore(frag, loader.nextSibling);
    } else {
      timeline.prepend(frag);
    }
    hasMoreHistory = Boolean(page.has_more_history);
    if (Number.isInteger(page.total_turns) && page.total_turns > totalTurnsCount) {
      totalTurnsCount = page.total_turns;
    }
    if (turns.length > 0 && turns[0].turn_id) {
      oldestLoadedTurnID = turns[0].turn_id;
      loadedTurnsCount += turns.length;
    }
    loadingOlderHistory = false;
    syncHistoryLoader();
    const deltaH = chatPane.scrollHeight - prevScrollHeight;
    chatPane.scrollTop = prevScrollTop + deltaH;
    if (chatPane.scrollHeight - chatPane.clientHeight - chatPane.scrollTop > 36) {
      $("jumpLatest").hidden = false;
    }
    trajectory.render();
  } catch (err) {
    if (activeConvId !== convId || gen !== selectionVersion) return;
    loadingOlderHistory = false;
    syncHistoryLoader("加载失败：" + (err?.message || "请重试"));
  }
}

function applySnapshot(snap) {
  const readingTop = chatPane.scrollTop;
  $("connectionNotice").hidden = true;
  contextBudget = snap.context || null;
  activeSessionId = snap.session_id || "";
  const turns = snap.turns || [];
  activeMCPServers = Array.isArray(snap.mcp_servers) ? snap.mcp_servers.map((s) => ({ ...s })) : [];
  activePendingInputs = snap.pending_inputs;
  queuePaused = snap.status === "idle" && activePendingInputs.length > 0;
  queueSynced = true;
  runTrace = [];
  draftElMap.clear();
  hasMoreHistory = Boolean(snap.has_more_history);
  totalTurnsCount = Number.isInteger(snap.total_turns) && snap.total_turns >= turns.length ? snap.total_turns : turns.length;
  loadedTurnsCount = turns.length;
  oldestLoadedTurnID = turns[0]?.turn_id || "";
  loadingOlderHistory = false;
  lastRenderedConvID = snap.conversation_id || activeConvId;

  trajectory.replace(turns, snap.items || []);
  const frag = renderBatchIntoFragment(turns, snap.items || []);
  if (hasMoreHistory) frag.prepend(buildHistoryLoaderEl());
  $("timeline").replaceChildren(frag);
  let draftHasReasoning = false;
  let draftHasText = false;
  for (const item of snap.draft_items || []) {
    if (item?.id && item?.message?.reasoning) {
      renderDelta(snap.active_turn_id, item.id, item.message.reasoning, "reasoning");
      draftHasReasoning = true;
    }
    if (item?.id && item?.message?.text) {
      renderDelta(snap.active_turn_id, item.id, item.message.text, "text");
      draftHasText = true;
    }
  }
  pendingApprovals.clear();
  (snap.pending_approvals || []).forEach((a) => pendingApprovals.set(a.id, a));
  renderApprovals();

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
  chatPane.scrollTop = readingTop;
  scrollToLatestIfFollowing();
  pushTrace("snapshot", `已同步快照 (${(snap.items || []).length} 条记录, ${turns.length}/${totalTurnsCount} 轮)`);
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

function showConnectionNotice(message) {
  $("connectionText").textContent = message;
  $("connectionNotice").hidden = false;
}

function scheduleReconnect(convId, delayMs = 1200) {
  if (activeConvId !== convId) return;
  teardownWS();
  queueSynced = false;
  showConnectionNotice("连接中断，正在重试。可继续编辑草稿。");
  setStatus("重新连接中…");
  notifySessionState();
  pendingApprovals.clear();
  renderApprovals();
  const retry = reconnectTimer = setTimeout(async () => {
    if (activeConvId !== convId) return;
    const rows = await loadConversations().catch(() => null);
    if (activeConvId !== convId || ws || retry !== reconnectTimer) return;
    if (rows && !rows.some(c => c.id === convId)) {
      discardComposerDraft(convId);
      selectConversation(rows[0]?.id || "", rows);
      return;
    }
    connectWS(convId);
  }, delayMs);
}

function connectWS(convId) {
  teardownWS();
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const turnLimit = convId === lastRenderedConvID && loadedTurnsCount > INITIAL_HISTORY_TURNS
    ? Math.min(200, loadedTurnsCount)
    : INITIAL_HISTORY_TURNS;
  const socket = new WebSocket(`${proto}//${location.host}/api/v1/ws?conversation_id=${encodeURIComponent(convId)}&token=${encodeURIComponent(token)}&turn_limit=${turnLimit}`);
  ws = socket;
  // 网络半开时可能既收不到首帧，也收不到关闭事件。
  reconnectTimer = setTimeout(() => scheduleReconnect(convId), 10000);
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
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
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
    if (data.type === "turn_started") {
      queuePaused = false;
      activeTurnId = data.turn_id || "";
      activeTurnCompacting = Boolean(data.turn?.compaction);
      if (data.turn) {
        const existed = trajectory.turns.has(data.turn.turn_id);
        trajectory.recordTurn(data.turn);
        if (!existed) {
          loadedTurnsCount++;
          totalTurnsCount++;
          if (!oldestLoadedTurnID) oldestLoadedTurnID = data.turn.turn_id;
          if (hasMoreHistory) syncHistoryLoader();
        }
      }
      activeTurnStartedAt = data.turn?.started_at || Date.now();
      activePhase = data.turn?.compaction ? "正在压缩上下文…" : "正在等待模型响应…";
      pushTrace("turn_started", `开始轮次 ${String(data.turn_id || "").slice(0, 14)}`);
      refreshConversations();
      notifySessionState();
    }
    if (data.type === "queue_updated" && Array.isArray(data.pending_inputs)) {
      activePendingInputs = data.pending_inputs;
      queuePaused = activePendingInputs.length > 0 && (queuePaused || Boolean(data.error));
      setStatus(data.status || currentStatus);
      pushTrace("queue", data.error || `待处理队列更新 (${activePendingInputs.length} 条)`);
      notifySessionState();
    } else if (data.status && data.status !== currentStatus) {
      setStatus(data.status);
    }
    if (data.type === "item_delta") {
      const kind = data.delta_kind || "text";
      renderDelta(data.turn_id, data.item_id, data.delta, kind);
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
      scrollToLatestIfFollowing();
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
      refreshConversations();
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
      draftElMap.clear();
      scrollToLatestIfFollowing();
      pendingApprovals.clear();
      renderApprovals();
      const statusText = turnStatusLabel(data.turn?.status || (data.error ? "failed" : "completed"));
      pushTrace("turn_finished", `轮次结束 · ${statusText}${data.error ? ` (${data.error})` : ""}`);
      refreshConversations();
      notifySessionState();
    }
  };
  socket.onclose = () => {
    if (socket !== ws || activeConvId !== convId) return;
    ws = null;
    scheduleReconnect(convId, 1200);
  };
}

function selectNewConversation(conv) {
  selectConversation(conv.id, [conv, ...conversationRows.filter(row => row.id !== conv.id)]);
  refreshConversations();
}

function selectConversation(convId, rows) {
  if (convId && activeConvId === convId && ws && !rows) {
    if (narrow.matches) setRail(false);
    return;
  }
  reviewedChatTurnID = "";
  selectionVersion++;
  if (activeConvId !== convId) {
    flushComposerDraft();
    trajectory.reset();
    contextBudget = undefined;
    lastBottom = 0;
    $("jumpLatest").hidden = true;
    hasMoreHistory = false;
    totalTurnsCount = 0;
    oldestLoadedTurnID = "";
    loadedTurnsCount = 0;
    loadingOlderHistory = false;
    lastRenderedConvID = "";
    draftElMap.clear();
  }
  activeConvId = convId;
  try { sessionStorage.setItem("aura.selected", convId); } catch {}
  const input = $("promptInput");
  input.value = getComposerDraft(convId).text;
  syncPromptHeight();
  $("connectionNotice").hidden = true;
  queueSynced = false;
  renderAttachmentDraft();
  activeSessionId = "";
  activeTurnId = "";
  activeTurnCompacting = false;
  activePendingInputs = [];
  queuePaused = false;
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
  showConversations(rows || conversationRows);
  if (!rows) refreshConversations();
}

function showConversations(rows) {
  conversationRows = rows;
  const selected = rows.find(c => c.id === activeConvId);
  renderConversationRows($("history"), rows);
  if (selected) {
    $("crumb").textContent = selected.title;
    conversationModelTarget = selected.model_target || null;
    conversationEffortChoices = selected.effort_choices || [];
    conversationHarnessID = selected.harness_id || "builtin";
    window.auraUpdateComposerModel?.();
  }
  $("composer").dataset.harness = selected?.harness_id || "builtin";
  notifySessionState();
}

async function loadConversations(render = true) {
  const reqSeq = ++convListReqSeq;
  const data = await api("/api/v1/conversations", {signal: AbortSignal.timeout(10000)});
  const rows = data.conversations || [];
  if (render && reqSeq === convListReqSeq) showConversations(rows);
  return rows;
}

async function refreshConversations() {
  try { await loadConversations(); }
  catch (error) { if (error.message !== "unauthorized") console.warn("会话列表暂时无法刷新", error); }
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
  if ($("detailsSheet").open) switchTab("chat");
  const mention = `\`${relPath}\` `;
  const start = input.selectionStart ?? input.value.length;
  const end = input.selectionEnd ?? input.value.length;
  const before = input.value.slice(0, start);
  const after = input.value.slice(end);
  const spacer = before && !/\s$/.test(before) ? " " : "";
  input.value = before + spacer + mention + after;
  input.dispatchEvent(new Event("input", {bubbles:true}));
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
  syncDetailsSheet();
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
  const version = selectionVersion;
  const conv = await api("/api/v1/conversations", { method: "POST", signal: AbortSignal.timeout(15000), body: JSON.stringify({ harness_id: harnessID, model_target: modelTarget }) });
  if (version !== selectionVersion) {
    refreshConversations();
    return null;
  }
  if (!activeConvId) {
    if (sendingDrafts.has("")) {
      sendingDrafts.set(conv.id, sendingDrafts.get(""));
      sendingDrafts.delete("");
    }
    saveComposerDraft(conv.id, getComposerDraft(""));
    discardComposerDraft("");
  }
  selectNewConversation(conv);
  if (conv.id === activeConvId) switchTab("chat");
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

$("checkReceipt").onclick = async () => {
  const id = activeConvId;
  const draft = getComposerDraft(id);
  draft.receipt = "checking";
  renderAttachmentDraft();
  let accepted;
  try {
    const path = "/api/v1/conversations/" + encodeURIComponent(id) + "/messages/receipt?client_request_id=" + encodeURIComponent(draft.requestId);
    const result = await api(path, {signal: AbortSignal.timeout(10000), cache: "no-store"});
    accepted = result?.accepted;
  } catch {
    // 查询失败不能视为未送达，原请求标识继续用于重试。
  }
  if (conversationDrafts.get(id) !== draft) return;
  if (accepted === true) {
    discardComposerDraft(id);
    if (activeConvId === id) {
      $("promptInput").value = "";
      $("promptInput").dispatchEvent(new Event("input", {bubbles:true}));
    }
    getComposerDraft(id).receipt = "accepted";
  } else {
    draft.receipt = accepted === false ? "unseen" : "failed";
  }
  if (activeConvId === id) renderAttachmentDraft();
};

async function submit(mode) {
  const input = $("promptInput");
  const draftID = activeConvId;
  const draft = getComposerDraft(draftID);
  const text = draft.text.trim();
  const files = draft.files;
  if (!text && !files.length) return;
  const reasoningEffort = selectedEffortChoice()?.value || "";
  let convID = draftID;
  sendingDrafts.set(draftID, draft);
  renderAttachmentDraft();
  try {
    if (window.auraCheckDraftSkills && !await window.auraCheckDraftSkills()) return;
    if (activeConvId !== draftID || getComposerDraft(draftID) !== draft || (draftID && !queueSynced)) return;
    if (!convID) {
      convID = await createConversation();
      if (!convID || activeConvId !== convID || getComposerDraft(convID) !== draft) return;
    }
    const path = "/api/v1/conversations/" + encodeURIComponent(convID) + "/messages";
    // 同一未确认草稿重试时复用 client_request_id，服务端去重避免重复起轮次或重复存附件。
    const requestId = draft.requestId || newClientRequestID();
    draft.requestId = requestId;
    draft.unconfirmed = true;
    draft.receipt = "";
    persistComposerDraft(convID);
    const payload = {client_request_id: requestId, text, mode, reasoning_effort: reasoningEffort};
    let body;
    if (files.length) {
      const form = new FormData();
      for (const [key, value] of Object.entries(payload)) form.set(key, value);
      for (const file of files) form.append("files", file);
      body = form;
    } else {
      body = JSON.stringify(payload);
    }
    const res = await fetch(path, {
      method: "POST", body, headers: files.length ? {Authorization:"Bearer " + token} : headers(),
      signal: AbortSignal.timeout(files.length ? 120000 : 30000),
    });
    if (res.status === 401) { authOverlay.style.display = "flex"; throw Error("unauthorized"); }
    if (res.status !== 202) {
      // 代理超时或返回意外响应时，上游仍可能已接收消息。
      if (res.status >= 500 || res.status === 408 || res.ok) throw Error("发送结果未知");
      draft.unconfirmed = false;
      const problem = await res.json().catch(() => null);
      throw Error(problem?.error || "请求被拒绝");
    }
    // 回执只消费提交时的草稿。发送期间重新输入相同文字也属于新草稿。
    const latest = conversationDrafts.get(convID);
    if (!latest) return;
    const remaining = latest.files.filter(file => !files.includes(file));
    saveComposerDraft(convID, {
      ...latest,
      requestId: latest === draft ? "" : latest.requestId,
      unconfirmed: latest === draft ? false : latest.unconfirmed,
      error: latest === draft ? "" : latest.error,
      text: latest === draft ? "" : latest.text,
      files: remaining,
    });
    if (activeConvId === convID && latest === draft) {
      input.value = "";
      input.dispatchEvent(new Event("input", { bubbles: true }));
    }
  } catch (e) {
    window.dispatchEvent(new CustomEvent("aura:submit-failed"));
    const latest = conversationDrafts.get(convID);
    const unknown = !!draft.unconfirmed;
    if (latest === draft) {
      const error = e.message === "unauthorized" ? "" : "发送失败，草稿已保留。" + String(e.message).slice(0, 160);
      saveComposerDraft(convID, {...latest, unconfirmed: unknown, requestId: unknown ? (draft.requestId || "") : "", error});
    }
    if (unknown) window.auraResyncSession(convID);
  } finally {
    sendingDrafts.delete(convID || draftID);
    renderAttachmentDraft();
  }
}

const narrow = matchMedia("(max-width: 760px)");
// 手机抽屉和桌面面板共用同一个检视区，保留轮次、选中步骤和文件状态。
function syncDetailsSheet() {
  const sheet = $("detailsSheet");
  if (narrow.matches && inspectorTab) {
    if (sheet.open) return;
    setRail(false);
    sheet.append($("diffView"));
    sheet.showModal();
  } else if (sheet.open) {
    sheet.close();
    sheet.after($("diffView"));
  }
}

// 仅从把手开始下滑。面板正文保留浏览器的滚动、选择和长按行为。
function bindMobileSheet(sheet, dismiss) {
  const grip = sheet.querySelector(".sheet-grip");
  let pointer = null, startY = 0;
  function finish() {
    if (pointer === null) return;
    const id = pointer;
    pointer = null;
    sheet.style.removeProperty("translate");
    if (grip.hasPointerCapture(id)) grip.releasePointerCapture(id);
    window.removeEventListener("blur", finish);
  }
  grip.onpointerdown = e => {
    if (pointer !== null || !e.isPrimary || e.button !== 0) return;
    grip.setPointerCapture(e.pointerId);
    pointer = e.pointerId;
    startY = e.clientY;
    window.addEventListener("blur", finish);
  };
  grip.onpointermove = e => {
    if (pointer === e.pointerId) sheet.style.translate = "0 " + Math.max(0, e.clientY - startY) + "px";
  };
  grip.onpointerup = e => {
    if (pointer !== e.pointerId) return;
    const close = e.clientY - startY >= Math.min(88, sheet.offsetHeight / 4);
    finish();
    if (close) dismiss();
  };
  grip.onpointercancel = grip.onlostpointercapture = e => {
    if (pointer === e.pointerId) finish();
  };
  sheet.addEventListener("close", finish);
  sheet.addEventListener("cancel", e => {
    e.preventDefault();
    finish();
    dismiss();
  });
  sheet.addEventListener("click", e => {
    if (e.target === sheet && e.clientY < sheet.getBoundingClientRect().top) dismiss();
  });
}
bindMobileSheet($("detailsSheet"), () => switchTab("chat"));
bindMobileSheet($("modelSheet"), () => $("modelSheet").close());

function setRail(open) {
  if (!open) closeConversationMenu();
  $("rail").hidden = !open;
  $("sidebar").setAttribute("aria-expanded", String(open));
  $("dismissSidebar").hidden = !open || !narrow.matches;
}
setRail(!narrow.matches);
narrow.addEventListener("change", () => {
  setRail(!narrow.matches);
  if (!narrow.matches) $("modelSheet").close();
  syncDetailsSheet();
});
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
    $("promptInput").dispatchEvent(new Event("input", {bubbles:true}));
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
  if (e.key === "Escape" && !$("gitActionMenu").hidden) {
    if ($("detailsSheet").open) e.preventDefault();
    closeGitActionMenu();
  }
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
$("composer").onsubmit = async (event) => {
  event.preventDefault();
  if ($("sendBtn").disabled) return;
  await submit($("mode").hidden ? "normal" : $("mode").value);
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
  if (document.hidden) flushComposerDraft();
  else syncComposerPointerHints();
});
if (window.visualViewport) {
  window.visualViewport.addEventListener("resize", () => {
    syncPromptHeight();
    if (document.activeElement === $("promptInput")) {
      $("composer").scrollIntoView({ block: "nearest" });
    }
  });
}
$("promptInput").addEventListener("input", event => {
  syncPromptHeight();
  const draft = getComposerDraft(activeConvId);
  conversationDrafts.set(activeConvId, {...draft, text: event.target.value, requestId: "", unconfirmed: false, receipt: "", error: ""});
  if (draft.error || draft.unconfirmed || draft.receipt) renderAttachmentDraft();
  clearTimeout(draftTimer);
  draftTimer = setTimeout(flushComposerDraft, 180);
});
window.addEventListener("pagehide", flushComposerDraft);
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

let booting = false;
async function boot() {
  if (booting) return;
  booting = true;
  bootReady = false;
  syncSendButton();
  $("promptInput").readOnly = true;
  $("attachBtn").disabled = true;
  $("retryConnection").disabled = true;
  try {
    const list = await loadConversations(false);
    let preferred = activeConvId;
    try { preferred ||= sessionStorage.getItem("aura.selected"); } catch {}
    const selected = list.find(c => c.id === preferred) || list[0];
    bootReady = true;
    $("promptInput").readOnly = false;
    selectConversation(selected?.id || "", list);
    window.auraRefreshModelHub?.();
  } catch (error) {
    if (error.message !== "unauthorized") showConnectionNotice("暂时无法加载会话，请检查网络或运行服务。");
  } finally {
    booting = false;
    $("retryConnection").disabled = false;
  }
}

function retryConnection() {
  if (!bootReady) return boot();
  if (activeConvId) scheduleReconnect(activeConvId, 0);
}

$("retryConnection").onclick = retryConnection;
window.addEventListener("online", retryConnection);
window.addEventListener("offline", () => {
  if (activeConvId) scheduleReconnect(activeConvId);
});
window.addEventListener("pageshow", event => {
  if (event.persisted) retryConnection();
});
boot();
