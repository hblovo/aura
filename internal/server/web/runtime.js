const icons = {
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
  stop:'<rect x="6" y="6" width="12" height="12" rx="2" fill="currentColor" stroke="none"/>'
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
let convListReqSeq = 0;
let lastReviewHash = "";
let lastReviewedFiles = [];
let ws = null;
let reconnectTimer = null;
const pendingApprovals = new Map();

const $ = (id) => document.getElementById(id);
const authOverlay = $("authOverlay");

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

function setStatus(status, queued = 0) {
  const pill = $("statusPill");
  pill.textContent = queued > 0 ? `${status} · 排队 ${queued}` : status;
  $("mode").hidden = $("stopBtn").hidden = status !== "running";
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

function renderDelta(itemId, delta) {
  if (!itemId || !delta) return;
  const timeline = $("timeline");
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
  div.textContent += delta;
  $("conversation").scrollTop = $("conversation").scrollHeight;
}

function renderItem(item) {
  const timeline = $("timeline");
  const existing = item.id ? timeline.querySelector(`[data-item-id="${CSS.escape(item.id)}"]`) : null;
  if (item.kind === "message" && item.message) {
    let div = existing;
    if (!div) {
      div = document.createElement("div");
      if (item.id) div.dataset.itemId = item.id;
    }
    div.className = "msg " + (item.message.role === "user" ? "user" : "assistant");
    if (!existing || div.dataset.draft) timeline.insertBefore(div, timeline.querySelector("[data-draft]"));
    delete div.dataset.draft;
    div.textContent = item.message.text;
  } else if (existing) {
    return;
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
  } else if (item.kind === "error" && item.error) {
    const div = document.createElement("div");
    div.className = "msg error";
    if (item.id) div.dataset.itemId = item.id;
    div.textContent = "Error: " + item.error.message;
    timeline.insertBefore(div, timeline.querySelector("[data-draft]"));
  }
  $("conversation").scrollTop = $("conversation").scrollHeight;
}

function applySnapshot(snap) {
  $("timeline").replaceChildren();
  (snap.items || []).forEach(renderItem);
  for (const item of snap.draft_items || []) {
    if (item?.id && item?.message?.text) renderDelta(item.id, item.message.text);
  }
  pendingApprovals.clear();
  (snap.pending_approvals || []).forEach((a) => pendingApprovals.set(a.id, a));
  renderApprovals();
  setStatus(snap.status || "idle", snap.queued_count || 0);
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
  setStatus("重新连接中…");
  pendingApprovals.clear();
  renderApprovals();
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    if (activeConvId === convId) connectWS(convId);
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
    if (data.status) setStatus(data.status, data.queued_count || 0);
    if (data.type === "item_delta") renderDelta(data.item_id, data.delta);
    if (data.type === "item_added" && data.item) renderItem(data.item);
    if (data.type === "approval_requested" && data.approval) {
      pendingApprovals.set(data.approval.id, data.approval);
      renderApprovals();
    }
    if (data.type === "approval_resolved" && data.approval) {
      pendingApprovals.delete(data.approval.id);
      renderApprovals();
    }
    if (data.type === "turn_finished") {
      for (const draft of $("timeline").querySelectorAll("[data-draft]")) draft.remove();
      pendingApprovals.clear();
      renderApprovals();
      loadConversations();
    }
  };
  socket.onclose = () => {
    if (socket !== ws || activeConvId !== convId) return;
    ws = null;
    scheduleReconnect(convId, 1200);
  };
}

async function selectConversation(convId) {
  activeConvId = convId;
  if (narrow.matches) setRail(false);
  $("timeline").replaceChildren();
  pendingApprovals.clear();
  renderApprovals();
  setStatus("连接中…");
  connectWS(convId);
  await loadConversations();
}

async function loadConversations() {
  const reqSeq = ++convListReqSeq;
  const data = await api("/api/v1/conversations");
  if (reqSeq !== convListReqSeq) return data.conversations || [];
  const list = $("history");
  list.innerHTML = "";
  (data.conversations || []).forEach((c) => {
    const el = document.createElement("button");
    el.className = "hist";
    if (c.id === activeConvId) el.setAttribute("aria-current", "page");
    const span = document.createElement("span");
    span.style.cssText = "overflow:hidden;text-overflow:ellipsis;white-space:nowrap;";
    span.textContent = c.title;
    const dot = document.createElement("span");
    dot.className = "dot" + (c.status === "running" ? " running" : "");
    el.append(span, dot);
    if (c.id === activeConvId) $("crumb").textContent = c.title;
    el.onclick = () => selectConversation(c.id);
    list.appendChild(el);
  });
  return data.conversations || [];
}

async function loadGitDiff() {
  try {
    const data = await api("/api/v1/git/status");
    lastReviewHash = data.review_hash || "";
    lastReviewedFiles = (data.files || []).map((f) => f.path);
    $("gitStatusBox").textContent = data.status || "工作区干净，没有未提交的变更。";
    const diffEl = $("gitDiffBox");
    diffEl.innerHTML = "";
    if (!data.diff) {
      diffEl.textContent = "暂无代码 Diff。";
      return;
    }
    data.diff.split("\n").forEach((line) => {
      const span = document.createElement("span");
      if (line.startsWith("+") && !line.startsWith("+++")) span.className = "diff-add";
      else if (line.startsWith("-") && !line.startsWith("---")) span.className = "diff-del";
      else if (line.startsWith("@@")) span.className = "diff-hunk";
      else span.style.display = "block";
      span.textContent = line;
      diffEl.appendChild(span);
    });
  } catch (e) {
    lastReviewHash = "";
    lastReviewedFiles = [];
    $("gitStatusBox").textContent = "读取 Git 状态失败: " + e.message;
  }
}

function switchTab(tab) {
  const isDiff = tab === "diff";
  $("diffView").hidden = !isDiff;
  $("tabDiff").setAttribute("aria-expanded", String(isDiff));
  if (isDiff) loadGitDiff();
}

async function createConversation() {
  const conv = await api("/api/v1/conversations", { method: "POST", body: JSON.stringify({}) });
  await selectConversation(conv.id);
  switchTab("chat");
}

async function submit(mode) {
  const input = $("promptInput");
  const text = input.value.trim();
  if (!text) return;
  try {
    if (!activeConvId) await createConversation();
    await api(`/api/v1/conversations/${encodeURIComponent(activeConvId)}/messages`, {
      method: "POST",
      body: JSON.stringify({ text, mode }),
    });
    // 服务确认接收后再清空草稿，失败时保留用户输入
    if (input.value.trim() === text) input.value = "";
  } catch (e) {
    if (String(e.message) !== "unauthorized") alert("发送失败: " + e.message);
  }
}

const narrow = matchMedia("(max-width: 760px)");
function setRail(open) {
  $("rail").hidden = !open;
  $("sidebar").setAttribute("aria-expanded", String(open));
  $("dismissSidebar").hidden = !open || !narrow.matches;
}
setRail(!narrow.matches);
narrow.addEventListener("change", () => setRail(!narrow.matches));
$("new").onclick = () => createConversation().catch(e => alert(e.message));
$("sidebar").onclick = () => setRail($("rail").hidden);
$("dismissSidebar").onclick = () => setRail(false);
$("project").onclick = () => {
  $("history").hidden = !$("history").hidden;
  $("project").setAttribute("aria-expanded", String(!$("history").hidden));
};
function filterHistory() {
  $("matches").replaceChildren();
  for (const row of $("history").children) {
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
$("tabChat").onclick = () => switchTab("chat");
$("tabDiff").onclick = () => switchTab($("diffView").hidden ? "diff" : "chat");
$("refreshDiffBtn").onclick = loadGitDiff;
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
$("promptInput").addEventListener("keydown", (e) => {
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); $("composer").requestSubmit(); }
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
