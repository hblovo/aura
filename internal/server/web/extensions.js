(() => {
  const dialog = $("extensionDialog");
  const input = $("promptInput");
  const options = $("skillOptions");
  const list = $("extensionList");
  const query = $("extensionQuery");
  const tabs = $("extensionTabs");
  const notice = $("extensionNotice");
  const composerNotice = $("composerSkillNotice");
  const base = "/api/v1/extensions";
  const skillTokenPattern = /^\/(skill:)?([a-z0-9]+(-[a-z0-9]+)*:)?[a-z0-9]+(-[a-z0-9]+)*$/;

  input.setAttribute("aria-autocomplete", "list");
  input.setAttribute("aria-controls", options.id);
  input.placeholder = "发消息，输入 / 选择技能…";

  let view = "skills";
  let catalog = { version: "", error: "", plugins: [], skills: [], hooks: [], servers: [] };
  let contextRows = [];
  let knownSkillNames = null;
  const everKnownSkills = new Set();
  let disabledPlugins = new Set();
  let draftRefreshTimer;
  let draftRequest;
  let skillRequestSeq = 0;
  let appliedSkillSeq = 0;
  let loading;
  let lastSessionConvId = "";
  let lastSessionHarness = "";

  const discoverControllers = new Map();
  const busyPlugins = new Set();
  const expandedServers = new Map();
  const expandedPlugins = new Set();
  let confirmDisableId = "";
  let transientNotice = "";
  let transientIsError = false;

  function element(tag, text, className) {
    const node = document.createElement(tag);
    if (text) node.textContent = text;
    if (className) node.className = className;
    return node;
  }

  function action(label, name, run, extraClass = "") {
    const button = element("button", label, "ext-action" + (extraClass ? " " + extraClass : ""));
    button.type = "button";
    button.setAttribute("aria-label", name);
    button.onclick = run;
    return button;
  }

  function getSessionCtx() {
    if (typeof window.auraGetSessionContext === "function") {
      return window.auraGetSessionContext();
    }
    return {
      convId: "",
      convTitle: $("crumb")?.textContent || "",
      harness: $("composer")?.dataset.harness || "builtin",
      status: "idle",
      mcpServers: [],
    };
  }

  function isNativeConversation() {
    return (getSessionCtx().harness || "builtin") === "builtin";
  }

  function showNotice(message, isError = false) {
    notice.textContent = message;
    notice.classList.toggle("is-error", Boolean(isError));
    notice.hidden = !message;
  }

  function formatTime(ms) {
    if (!ms) return "";
    if (typeof formatClock === "function") return formatClock(ms);
    const d = new Date(ms);
    return [d.getHours(), d.getMinutes(), d.getSeconds()].map((n) => String(n).padStart(2, "0")).join(":");
  }

  function abortAllDiscoveries() {
    for (const ctrl of discoverControllers.values()) {
      ctrl.abort();
    }
    discoverControllers.clear();
  }

  function row(name, description, source, badges = []) {
    const article = element("article");
    const copy = element("div", "", "ext-copy");
    const heading = element("div", "", "ext-title");
    heading.append(element("strong", name));
    if (source) heading.append(element("small", source));
    for (const b of badges) {
      heading.append(element("span", b.text, "ext-badge" + (b.tone ? " is-" + b.tone : "")));
    }
    copy.append(heading);
    if (description) copy.append(element("p", description));
    article.append(copy);
    return { article, copy };
  }

  async function readCatalog(signal) {
    const seq = ++skillRequestSeq;
    const res = await fetch(base, { signal, headers: headers() });
    if (res.status === 401) {
      authOverlay.style.display = "flex";
      throw new Error("unauthorized");
    }
    const text = await res.text();
    let data;
    try {
      data = JSON.parse(text);
    } catch {
      throw new Error(text || "扩展目录响应无效");
    }
    if (!res.ok && !(res.status === 422 && Array.isArray(data.plugins))) {
      throw new Error(data.error || `HTTP ${res.status}`);
    }
    signal?.throwIfAborted();
    // 草稿刷新与目录、候选查询可能并发，晚到的旧响应不能撤销新状态。
    if (seq > appliedSkillSeq) {
      appliedSkillSeq = seq;
      knownSkillNames = data.error ? null : new Set(data.skills.map(skill => skill.name));
      disabledPlugins = new Set(data.plugins.filter(plugin => !plugin.enabled).map(plugin => plugin.id));
      for (const name of knownSkillNames || []) everKnownSkills.add(name);
      validateComposerDraftSkills();
    }
    return data;
  }

  async function fetchCatalog(signal) {
    catalog = await readCatalog(signal);
    return catalog;
  }

  function draftSkillTokens() {
    if (!isNativeConversation()) return [];
    return input.value.split(/\s+/).filter(token => skillTokenPattern.test(token));
  }

  function showDraftNotice(message) {
    composerNotice.textContent = message;
    composerNotice.hidden = !message;
  }

  function validateComposerDraftSkills() {
    const invalid = new Set();
    if (knownSkillNames) {
      for (const token of draftSkillTokens()) {
        const name = token.slice(1).replace(/^skill:/, "");
        if (knownSkillNames.has(name)) continue;
        const plugin = name.includes(":") && name.split(":")[0];
        if (token.startsWith("/skill:") || disabledPlugins.has(plugin) || everKnownSkills.has(name)) {
          invalid.add("/" + name);
        }
      }
    }
    showDraftNotice(invalid.size
      ? `草稿中的技能引用 ${[...invalid].join("、")} 已失效，请修改引用或重新启用插件。`
      : "");
    return invalid.size === 0;
  }

  // 仅在前台草稿包含技能引用时检查其他设备或 CLI 的变更。
  function scheduleDraftRefresh(delay = 3000) {
    clearTimeout(draftRefreshTimer);
    if (document.hidden || !draftSkillTokens().length) {
      draftRequest?.abort();
      return;
    }
    draftRefreshTimer = setTimeout(refreshDraftSkills, delay);
  }

  async function refreshDraftSkills() {
    draftRequest?.abort();
    const request = new AbortController();
    draftRequest = request;
    try {
      const data = await readCatalog(request.signal);
      if (data.error) {
        showDraftNotice("扩展目录加载失败，请修复配置后重试。");
        return false;
      }
      return validateComposerDraftSkills();
    } catch (err) {
      if (!request.signal.aborted && err.message !== "unauthorized") {
        showDraftNotice("暂时无法核对技能，请检查连接后重试。");
      }
      return false;
    } finally {
      if (draftRequest === request) {
        draftRequest = null;
        scheduleDraftRefresh();
      }
    }
  }

  window.auraCheckDraftSkills = async () => {
    if (!draftSkillTokens().length) return true;
    clearTimeout(draftRefreshTimer);
    return refreshDraftSkills();
  };

  document.addEventListener("visibilitychange", () => scheduleDraftRefresh(0));

  function addSkill(skill) {
    const { article } = row("/" + skill.name, skill.description, skill.source);
    const preview = element("details", "", "ext-preview");
    preview.append(element("summary", "查看指令"));
    preview.ontoggle = async () => {
      if (!preview.open || preview.querySelector("pre")) return;
      const text = element("pre", "正在读取…");
      preview.append(text);
      try {
        const data = await api(base + "/skills/" + encodeURIComponent(skill.name), { signal: loading?.signal });
        text.textContent = data.content;
      } catch (err) {
        text.textContent = err.message;
      }
    };
    const insert = action("引用", "引用 " + skill.name, () => {
      dialog.close();
      if (narrow.matches) setRail(false);
      insertSkill(skill.name, input.selectionStart, input.selectionEnd);
    });
    insert.disabled = !isNativeConversation();
    article.append(insert, preview);
    list.append(article);
  }

  function buildPluginImpactSummary(plugin) {
    const skillCount = (plugin.skills || []).length;
    const hookCount = (plugin.hooks || []).length;
    const serverCount = (plugin.servers || []).length;
    const overridden = new Set(plugin.overridden_servers || []);
    const activeServers = (plugin.servers || []).filter((id) => !overridden.has(id));
    const parts = [];
    if (skillCount) parts.push(`${skillCount} 项技能`);
    if (hookCount) parts.push(`${hookCount} 个 Hook`);
    if (activeServers.length) parts.push(`${activeServers.length} 个 MCP 服务`);
    let msg = parts.length
      ? `停用后将移除 ${parts.join("、")}，文件仍保留在安装目录中。`
      : "停用后将不再加载该插件，文件仍保留在安装目录中。";
    if (overridden.size > 0) {
      msg += `同名独立配置的 MCP（${Array.from(overridden).join("、")}）将继续生效。`;
    }
    return msg;
  }

  async function togglePlugin(plugin, targetEnabled) {
    if (busyPlugins.has(plugin.id)) return;
    busyPlugins.add(plugin.id);
    transientNotice = "";
    transientIsError = false;
    render();
    try {
      const res = await fetch(base + "/plugins/" + encodeURIComponent(plugin.id) + "/enabled", {
        method: "PUT",
        headers: headers(),
        body: JSON.stringify({ enabled: targetEnabled, version: catalog.version }),
      });
      if (res.status === 401) {
        authOverlay.style.display = "flex";
        dialog.close();
        return;
      }
      const text = await res.text();
      let payload = null;
      try {
        payload = text ? JSON.parse(text) : null;
      } catch {}

      if (res.status === 409) {
        confirmDisableId = "";
        await fetchCatalog().catch(() => {});
        transientNotice = payload?.error || "插件配置已在其他位置更新，已刷新最新状态，请确认后重试。";
        transientIsError = true;
        return;
      }
      if (res.status === 422) {
        transientNotice = payload?.error || "校验失败，已保留原插件配置。";
        transientIsError = true;
        return;
      }
      if (!res.ok) {
        transientNotice = payload?.error || text || `操作失败（HTTP ${res.status}）`;
        transientIsError = true;
        return;
      }

      confirmDisableId = "";
      await fetchCatalog();
      const running = getSessionCtx().status === "running";
      const suffix = running ? "（本轮继续使用，下一轮生效）" : "";
      transientNotice = `${targetEnabled ? "已启用" : "已停用"}插件 ${plugin.name}${suffix}`;
      transientIsError = false;
    } catch {
      // 网络中断后先重新查询状态，再决定是否重试。
      try {
        await fetchCatalog();
        const latest = (catalog.plugins || []).find((p) => p.id === plugin.id);
        if (latest && latest.enabled === targetEnabled) {
          confirmDisableId = "";
          transientNotice = `网络中断后已核对状态：插件 ${plugin.name} 已${targetEnabled ? "启用" : "停用"}。`;
          transientIsError = false;
        } else {
          confirmDisableId = "";
          transientNotice = "网络中断，已重新查询最新状态（尚未变更），请确认后重试。";
          transientIsError = true;
        }
      } catch {
        confirmDisableId = "";
        transientNotice = "网络连接失败，请稍后刷新核对状态再重试。";
        transientIsError = true;
      }
    } finally {
      busyPlugins.delete(plugin.id);
      render();
    }
  }

  function addPlugin(plugin) {
    const badges = [];
    if (plugin.status === "enabled") badges.push({ text: "已启用", tone: "ok" });
    else if (plugin.status === "error") badges.push({ text: "清单错误", tone: "err" });
    else badges.push({ text: "已停用" });

    const counts = `${(plugin.skills || []).length} 项技能 · ${(plugin.hooks || []).length} 个 Hook · ${(plugin.servers || []).length} 个 MCP`;
    const title = plugin.name && plugin.name !== plugin.id ? `${plugin.name} (${plugin.id})` : (plugin.name || plugin.id);
    const { article, copy } = row(title, plugin.description, plugin.version, badges);
    copy.append(element("div", counts, "ext-meta"));
    if (plugin.error) {
      copy.append(element("div", "清单问题：" + plugin.error, "ext-error-line"));
    }

    const busy = busyPlugins.has(plugin.id);
    const actions = element("div", "", "ext-actions");
    if (plugin.enabled) {
      const btn = action(busy ? "处理中…" : "停用", "停用 " + plugin.id, () => {
        confirmDisableId = confirmDisableId === plugin.id ? "" : plugin.id;
        render();
      }, "is-danger");
      btn.disabled = busy;
      actions.append(btn);
    } else {
      const btn = action(busy ? "处理中…" : "启用", "启用 " + plugin.id, () => togglePlugin(plugin, true));
      btn.disabled = busy;
      actions.append(btn);
    }
    article.append(actions);

    if (confirmDisableId === plugin.id && plugin.enabled) {
      const box = element("div", "", "ext-confirm");
      box.append(element("p", buildPluginImpactSummary(plugin)));
      if (getSessionCtx().status === "running") {
        box.append(element("div", "当前会话正在执行：本轮继续使用，下一轮生效。", "ext-confirm-warn"));
      }
      const rowBtns = element("div", "", "ext-confirm-actions");
      const confirmBtn = action(busy ? "停用中…" : "确认停用", "确认停用 " + plugin.id, () => togglePlugin(plugin, false), "is-danger");
      confirmBtn.disabled = busy;
      const cancelBtn = action("取消", "取消停用 " + plugin.id, () => {
        confirmDisableId = "";
        render();
      }, "is-secondary");
      cancelBtn.disabled = busy;
      rowBtns.append(confirmBtn, cancelBtn);
      box.append(rowBtns);
      article.append(box);
    }

    const details = element("details", "", "ext-preview");
    details.open = expandedPlugins.has(plugin.id);
    details.append(element("summary", "查看包含能力"));
    details.ontoggle = () => {
      if (details.open) expandedPlugins.add(plugin.id);
      else expandedPlugins.delete(plugin.id);
    };
    const box = element("div", "", "ext-detail-box");
    const overridden = new Set(plugin.overridden_servers || []);
    const addSection = (label, items, formatter) => {
      if (!items || !items.length) return;
      box.append(element("strong", label));
      const ul = element("ul", "", "ext-detail-list");
      for (const entry of items) {
        const li = element("li");
        formatter(li, entry);
        ul.append(li);
      }
      box.append(ul);
    };
    addSection("技能", plugin.skills, (li, s) => { li.textContent = "/" + s; });
    addSection("Hook", plugin.hooks, (li, h) => { li.textContent = h; });
    addSection("MCP 服务", plugin.servers, (li, s) => {
      li.textContent = overridden.has(s) ? `${s}（已被用户独立配置覆盖）` : s;
    });
    if (plugin.error) {
      box.append(element("div", "校验错误：" + plugin.error, "ext-error-line"));
    }
    if (!(plugin.skills?.length || plugin.hooks?.length || plugin.servers?.length || plugin.error)) {
      box.append(element("div", "该插件未声明技能、Hook 或 MCP 服务。", "ext-detail-note"));
    }
    box.append(element("div", `安装标识：${plugin.id} · 停用不会删除安装目录中的文件。`, "ext-detail-note"));
    details.append(box);
    article.append(details);
    list.append(article);
  }

  async function discoverServer(server) {
    const ctx = getSessionCtx();
    if (!ctx.convId || !isNativeConversation() || server.disabled || ctx.status === "running") return;
    if (discoverControllers.has(server.id)) return;

    const convId = ctx.convId;
    const ctrl = new AbortController();
    discoverControllers.set(server.id, ctrl);
    transientNotice = "";
    transientIsError = false;
    render();
    try {
      const res = await fetch(
        `/api/v1/conversations/${encodeURIComponent(convId)}/mcp/${encodeURIComponent(server.id)}/discover`,
        { method: "POST", headers: headers(), signal: ctrl.signal },
      );
      if (ctrl.signal.aborted || getSessionCtx().convId !== convId) return;
      if (res.status === 401) {
        authOverlay.style.display = "flex";
        dialog.close();
        return;
      }
      const text = await res.text();
      let payload = null;
      try {
        payload = text ? JSON.parse(text) : null;
      } catch {}
      if (!res.ok) {
        transientNotice = payload?.error || text || `检查失败（HTTP ${res.status}）`;
        transientIsError = true;
        return;
      }
      // MCP 发现状态仅由 Session 通过 WebSocket 事件与快照单向同步，避免晚到的 HTTP 响应覆盖更新状态。
      const state = expandedServers.get(server.id) || { open: false, query: "" };
      state.open = true;
      expandedServers.set(server.id, state);
    } catch (err) {
      if (ctrl.signal.aborted || getSessionCtx().convId !== convId) return;
      transientNotice = "检查服务失败：" + (err?.message || "网络异常");
      transientIsError = true;
    } finally {
      if (discoverControllers.get(server.id) === ctrl) {
        discoverControllers.delete(server.id);
      }
      if (dialog.open && view === "servers") render();
    }
  }

  function renderMCPToolList(container, st, searchQuery) {
    container.replaceChildren();
    if (!st.ok) {
      container.append(element("div", st.error || "连接 MCP 服务失败", "ext-error-line"));
      if (st.last_success_at) {
        container.append(element("div", `上次成功时间：${formatTime(st.last_success_at)}，可稍后重试。`, "ext-detail-note"));
      }
      return;
    }
    const tools = st.tools || [];
    if (tools.length === 0) {
      if (st.filtered_out > 0) {
        container.append(element("div", `服务共提供 ${st.total_tools} 项工具，已全部被白名单过滤。`, "ext-detail-note"));
      } else {
        container.append(element("div", "检查成功，该服务当前返回 0 项工具。", "ext-detail-note"));
      }
      return;
    }
    if (st.filtered_out > 0) {
      container.append(element("div", `已展示 ${tools.length} 项工具，另有 ${st.filtered_out} 项被白名单过滤。`, "ext-detail-note"));
    }
    const term = (searchQuery || "").trim().toLowerCase();
    const matched = term
      ? tools.filter((t) => [t.name, t.description].join(" ").toLowerCase().includes(term))
      : tools;
    if (matched.length === 0) {
      container.append(element("div", "没有匹配的 MCP 工具。", "ext-detail-note"));
      return;
    }
    for (const tool of matched) {
      const card = element("div", "", "ext-mcp-tool");
      const head = element("div", "", "ext-mcp-tool-head");
      head.append(element("strong", tool.name));
      card.append(head);
      if (tool.description) {
        card.append(element("div", tool.description, "ext-mcp-tool-desc"));
      }
      const modelRow = element("div", "", "ext-mcp-model");
      modelRow.append("模型调用名：", element("code", tool.model_name));
      card.append(modelRow);
      if (tool.parameters) {
        let formatted = "";
        try {
          formatted = JSON.stringify(
            typeof tool.parameters === "string" ? JSON.parse(tool.parameters) : tool.parameters,
            null,
            2,
          );
        } catch {
          formatted = String(tool.parameters);
        }
        if (formatted && formatted !== "null" && formatted !== "{}") {
          const schemaDetails = element("details", "", "ext-preview");
          schemaDetails.append(element("summary", "输入参数说明"));
          schemaDetails.append(element("pre", formatted));
          card.append(schemaDetails);
        }
      }
      container.append(card);
    }
  }

  function addServer(server, sessionMCPMap, ctx) {
    const native = isNativeConversation();
    const st = native ? sessionMCPMap.get(server.id) : null;
    const checking = discoverControllers.has(server.id);
    const retiringNextTurn = Boolean(st?.live && (server.disabled || server.retiring));
    const stale = Boolean(!retiringNextTurn && st && st.config_version && server.config_hash && st.config_version !== server.config_hash);
    const count = st?.tools?.length || 0;

    const badges = [];
    if (retiringNextTurn) {
      badges.push({ text: `本轮可用 ${count} 项`, tone: "live" });
      badges.push({ text: "本轮可用，下一轮停用", tone: "warn" });
    } else if (server.disabled) {
      badges.push({ text: "已停用" });
    } else if (checking) {
      badges.push({ text: "检查中", tone: "warn" });
    } else if (!st) {
      badges.push({ text: "尚未检查" });
    } else if (!st.ok) {
      badges.push({ text: "检查失败", tone: "err" });
    } else if (st.live) {
      badges.push({ text: `本轮可用 ${count} 项`, tone: "live" });
    } else {
      badges.push({ text: `上次发现 ${count} 项`, tone: "ok" });
    }
    if (stale) {
      badges.push({ text: "配置已变更", tone: "stale" });
    }

    const stateLabel = retiringNextTurn
      ? "本轮可用，下一轮停用"
      : (server.disabled ? "已停用" : server.required ? "必需" : "可选");
    const desc = server.retiring ? "所属插件或配置已停用，本轮连接继续有效，下一轮起不再加载" : `${server.type} · ${stateLabel}`;
    const { article, copy } = row(server.id, desc, server.plugin, badges);

    const metaParts = [];
    if (st) {
      metaParts.push(st.source === "turn" ? "来源：本轮执行" : "来源：手动检查");
      if (st.checked_at) metaParts.push("最近检查：" + formatTime(st.checked_at));
      if (!st.ok && st.last_success_at) metaParts.push("上次成功：" + formatTime(st.last_success_at));
    }
    if (metaParts.length > 0) {
      copy.append(element("div", metaParts.join(" · "), "ext-meta"));
    }

    if (native && !server.disabled) {
      const actions = element("div", "", "ext-actions");
      const label = checking ? "检查中…" : (st && !st.ok ? "重试检查" : "检查工具");
      const btn = action(label, "检查工具 " + server.id, () => discoverServer(server));
      btn.disabled = checking || !ctx.convId || ctx.status === "running";
      actions.append(btn);
      if (server.type === "stdio") {
        actions.append(element("span", "将启动本机进程", "ext-hint"));
      }
      article.append(actions);
    }

    if (st) {
      const state = expandedServers.get(server.id) || { open: false, query: "" };
      const details = element("details", "", "ext-preview");
      details.open = state.open;
      const summaryText = !st.ok
        ? "查看失败原因"
        : `查看工具清单（${count} 项）`;
      details.append(element("summary", summaryText));
      details.ontoggle = () => {
        const cur = expandedServers.get(server.id) || { open: false, query: "" };
        cur.open = details.open;
        expandedServers.set(server.id, cur);
      };

      const box = element("div", "", "ext-detail-box");
      const resultsEl = element("div", "", "ext-detail-results");
      if (st.ok && count > 0) {
        const search = element("input", "", "ext-mcp-search");
        search.type = "search";
        search.placeholder = "按原始工具名或描述搜索";
        search.setAttribute("aria-label", `搜索 ${server.id} 的工具`);
        search.value = state.query;
        search.oninput = () => {
          const cur = expandedServers.get(server.id) || { open: true, query: "" };
          cur.query = search.value;
          expandedServers.set(server.id, cur);
          renderMCPToolList(resultsEl, st, search.value);
        };
        box.append(search);
      }
      renderMCPToolList(resultsEl, st, state.query);
      box.append(resultsEl);
      details.append(box);
      article.append(details);
    }

    list.append(article);
  }

  function updateViewNotice() {
    if (transientNotice) {
      showNotice(transientNotice, transientIsError);
      return;
    }
    if (catalog.error) {
      const hint = view === "plugins"
        ? `${catalog.error} 可在下方定位异常插件并停用。`
        : `${catalog.error} 如为插件清单问题，可切换到「插件」页停用。`;
      showNotice(hint, true);
      return;
    }
    if (view === "skills" && !isNativeConversation()) {
      showNotice("切换到内置 Agent 后可引用这些技能。");
      return;
    }
    if (view === "servers" && !isNativeConversation()) {
      showNotice("当前会话使用外部引擎，MCP 服务由外部宿主管理，此处仅展示原生配置。");
      return;
    }
    if (view === "plugins" && getSessionCtx().status === "running") {
      showNotice("当前会话正在运行：插件启停变更将在本轮结束后生效（本轮继续使用，下一轮生效）。");
      return;
    }
    showNotice("");
  }

  function render() {
    list.replaceChildren();
    updateViewNotice();
    const term = query.value.trim().toLowerCase();
    const ctx = getSessionCtx();

    if (view === "skills") {
      for (const item of catalog.skills || []) {
        if (term && ![item.name, item.description].join(" ").toLowerCase().includes(term)) continue;
        addSkill(item);
      }
    } else if (view === "plugins") {
      for (const item of catalog.plugins || []) {
        addPlugin(item);
      }
    } else if (view === "servers") {
      const bar = element("div", "", "ext-session-bar");
      bar.append(
        element("span", `当前会话：${ctx.convTitle || "未选择会话"}`),
        element("span", `引擎：${isNativeConversation() ? "内置 Agent" : ctx.harness}`),
      );
      if (isNativeConversation() && ctx.status === "running") {
        bar.append(element("span", "轮次执行中，优先展示本轮工具清单"));
      }
      list.append(bar);
      const mcpMap = new Map();
      for (const st of ctx.mcpServers || []) {
        if (st?.server_id) mcpMap.set(st.server_id, st);
      }
      const configuredIDs = new Set();
      let renderedCount = 0;
      for (const item of catalog.servers || []) {
        configuredIDs.add(item.id);
        addServer(item, mcpMap, ctx);
        renderedCount++;
      }
      if (isNativeConversation()) {
        for (const st of ctx.mcpServers || []) {
          if (st?.live && st.server_id && !configuredIDs.has(st.server_id)) {
            addServer({ id: st.server_id, type: "本轮连接", disabled: true, retiring: true, plugin: "" }, mcpMap, ctx);
            renderedCount++;
          }
        }
      }
      if (renderedCount > 0) return;
    } else if (view === "hooks") {
      for (const item of catalog.hooks || []) {
        const failure = item.on_failure === "block" ? "失败时拦截" : "失败时继续";
        const { article } = row(item.event, (item.matcher || "全部匹配") + " · " + item.timeout + " 秒 · " + failure, item.source);
        list.append(article);
      }
    } else if (view === "context") {
      for (const item of contextRows) {
        const { article } = row(item.name, "", item.source);
        article.append(element("pre", item.text || "暂无内容"));
        list.append(article);
      }
    }

    if (view !== "servers" && list.childElementCount) return;
    const empty = {
      skills: "将 SKILL.md 放入工作区的 .agents/skills/<技能名>/，然后刷新。",
      plugins: "在运行 Aura 的机器上执行 aura plugin install <插件目录>，然后刷新。",
      hooks: "在 Aura 配置目录的 hooks/ 中添加 YAML 文件，然后刷新。",
      servers: "在 Aura 配置目录的 mcp_servers/ 中添加服务配置，然后刷新。",
    };
    list.append(element("p", term ? "没有符合条件的扩展" : (empty[view] || "暂无内容"), "ext-empty"));
  }

  async function loadView(next) {
    loading?.abort();
    loading = new AbortController();
    const { signal } = loading;
    view = next;
    confirmDisableId = "";
    transientNotice = "";
    transientIsError = false;
    for (const tab of tabs.children) tab.setAttribute("aria-pressed", String(tab.dataset.view === next));
    query.value = "";
    query.disabled = true;
    $("extensionFilter").hidden = next !== "skills";
    updateViewNotice();
    list.replaceChildren(element("p", "正在读取…", "ext-empty"));
    list.scrollTop = 0;
    try {
      if (next === "context") {
        const data = await api(base + "/context", { signal });
        if (signal.aborted) return;
        contextRows = [
          { name: "目录规则", source: "AGENTS.md", text: data.rules?.trim() },
          { name: "用户记忆", source: "user/MEMORY.md", text: data.user },
          { name: "项目记忆", source: "project/MEMORY.md", text: data.project },
        ];
      } else {
        await fetchCatalog(signal);
        if (signal.aborted) return;
      }
      query.disabled = false;
      render();
    } catch (err) {
      if (signal.aborted) return;
      list.replaceChildren(element("p", err.message, "ext-empty"));
      if (err.message === "unauthorized") dialog.close();
    }
  }

  $("openExtensions").onclick = () => {
    const ctx = getSessionCtx();
    lastSessionConvId = ctx.convId;
    lastSessionHarness = ctx.harness;
    dialog.showModal();
    loadView("skills");
  };
  $("closeExtensions").onclick = () => dialog.close();
  dialog.addEventListener("close", () => {
    loading?.abort();
    abortAllDiscoveries();
    confirmDisableId = "";
  });
  $("reloadExtensions").onclick = () => loadView(view);
  for (const tab of tabs.children) tab.onclick = () => loadView(tab.dataset.view);
  query.oninput = render;

  window.addEventListener("aura:session-state", () => {
    const ctx = getSessionCtx();
    const switched = ctx.convId !== lastSessionConvId || ctx.harness !== lastSessionHarness;
    if (switched) {
      lastSessionConvId = ctx.convId;
      lastSessionHarness = ctx.harness;
      abortAllDiscoveries();
      expandedServers.clear();
      scheduleDraftRefresh(0);
    }
    validateComposerDraftSkills();
    if (dialog.open && (view === "servers" || view === "plugins" || view === "skills")) {
      render();
    }
  });

  let lookup;
  let skills;
  let selected = 0;
  function dismiss() {
    lookup?.abort();
    lookup = null;
    skills = null;
    options.hidden = true;
    options.replaceChildren();
    input.removeAttribute("aria-activedescendant");
  }

  function insertSkill(name, start, end) {
    dismiss();
    const before = start && !/\s/.test(input.value[start - 1]) ? " " : "";
    const after = /\s/.test(input.value.slice(end, end + 1)) ? "" : " ";
    input.setRangeText(before + "/" + name + after, start, end, "end");
    input.focus();
    input.dispatchEvent(new Event("input", { bubbles: true }));
    dismiss();
  }

  function getToken() {
    if (!isNativeConversation() || document.activeElement !== input || input.selectionStart !== input.selectionEnd) return;
    const end = input.selectionStart;
    const match = input.value.slice(0, end).match(/(?:^|\s)(\/[a-z0-9:-]*)$/i);
    if (!match || /\S/.test(input.value.slice(end, end + 1))) return;
    return { start: end - match[1].length, end, term: match[1].slice(1).replace(/^skill:/, "").toLowerCase() };
  }

  function select(index) {
    const count = options.children.length;
    selected = (index + count) % count;
    for (const option of options.children) option.setAttribute("aria-selected", "false");
    const option = options.children[selected];
    option.setAttribute("aria-selected", "true");
    input.setAttribute("aria-activedescendant", option.id);
    option.scrollIntoView({ block: "nearest" });
  }

  async function suggest() {
    if (!getToken()) return dismiss();
    if (!lookup) {
      lookup = new AbortController();
      const { signal } = lookup;
      try {
        const data = await readCatalog(signal);
        if (signal.aborted) return;
        skills = data.skills;
      } catch {
        if (!signal.aborted) dismiss();
        return;
      }
    }
    const token = getToken();
    if (!skills || !token) return;
    options.replaceChildren();
    for (const skill of skills.filter((s) => s.name.includes(token.term))) {
      const option = element("button");
      option.type = "button";
      option.tabIndex = -1;
      option.id = "skillOption" + options.childElementCount;
      option.setAttribute("role", "option");
      option.append(element("strong", "/" + skill.name), element("span", skill.description));
      option.onmousedown = (e) => e.preventDefault();
      option.onclick = () => insertSkill(skill.name, token.start, token.end);
      options.append(option);
    }
    options.hidden = !options.childElementCount;
    if (!options.hidden) select(0);
    else input.removeAttribute("aria-activedescendant");
  }

  input.addEventListener("input", (e) => {
    validateComposerDraftSkills();
    if (!e.isComposing) {
      suggest();
      scheduleDraftRefresh(knownSkillNames || lookup ? 3000 : 150);
    }
  });
  input.addEventListener("click", suggest);
  input.addEventListener("compositionstart", dismiss);
  input.addEventListener("blur", (e) => {
    if (!options.contains(e.relatedTarget)) dismiss();
  });
  document.addEventListener("pointerdown", (e) => {
    if (e.target !== input && !options.contains(e.target)) dismiss();
  });
  input.addEventListener("keydown", (e) => {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.key === "Enter" && matchMedia("(pointer: coarse)").matches) {
      if (lookup || !options.hidden) dismiss();
      return;
    }
    if (!lookup) return;
    if (e.key === "Escape") { e.preventDefault(); dismiss(); return; }
    if (["Home", "End", "ArrowLeft", "ArrowRight"].includes(e.key)) return dismiss();
    if (options.hidden) return;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      select(selected + (e.key === "ArrowDown" ? 1 : -1));
    } else if ((e.key === "Enter" || e.key === "Tab") && !e.shiftKey) {
      e.preventDefault();
      options.children[selected].click();
    }
  }, true);
  $("composer").addEventListener("submit", () => {
    dismiss();
  });
  window.addEventListener("aura:submit-failed", () => scheduleDraftRefresh(0));
})();
