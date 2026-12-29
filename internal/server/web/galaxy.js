// Aura 模型星系引擎 + 多供应商接入与容灾路由工作室
(function () {
  const SVG_NS = "http://www.w3.org/2000/svg";

  // 12 家 AI 公司星轨的 Kepler 轨道参数（内轨稍快、外轨优雅舒缓，错开相位避免遮挡）
  const ORBIT_PARAMS = [
    { speed: 0.21, phase: 0.3, dir: 1 },
    { speed: 0.18, phase: 2.4, dir: -1 },
    { speed: 0.16, phase: 4.5, dir: 1 },
    { speed: 0.14, phase: 1.1, dir: 1 },
    { speed: 0.125, phase: 3.6, dir: -1 },
    { speed: 0.112, phase: 5.4, dir: 1 },
    { speed: 0.1, phase: 0.8, dir: -1 },
    { speed: 0.09, phase: 2.9, dir: 1 },
    { speed: 0.082, phase: 4.9, dir: -1 },
    { speed: 0.074, phase: 1.8, dir: 1 },
    { speed: 0.067, phase: 3.9, dir: -1 },
    { speed: 0.06, phase: 5.9, dir: 1 }
  ];

  // ==================== 通用旋转星系渲染组件 ====================
  class OrbitalGalaxy {
    constructor(container, opts = {}) {
      this.container = container;
      this.mini = Boolean(opts.mini);
      this.onSelect = opts.onSelect || (() => {});
      this.onCoreClick = opts.onCoreClick || (() => {});
      this.presets = [];
      this.configuredMap = new Map();
      this.activePresetIDs = new Set();
      this.primaryPresetID = "";
      this.selectedPresetID = "";
      this.hoveredPresetID = "";
      this.paused = false;
      this.onlyConfiguredHighlight = false;
      this.rafId = 0;
      this.lastTime = 0;
      this.elapsed = 0;
      this.nodes = [];
      this.reducedMotion = matchMedia("(prefers-reduced-motion: reduce)").matches;
      this.buildDOM();
    }

    buildDOM() {
      this.container.innerHTML = "";
      this.stage = document.createElement("div");
      this.stage.className = "galaxy-stage" + (this.mini ? " is-mini" : "");

      this.svg = document.createElementNS(SVG_NS, "svg");
      this.svg.classList.add("galaxy-svg");
      this.starsGroup = document.createElementNS(SVG_NS, "g");
      this.ringsGroup = document.createElementNS(SVG_NS, "g");
      this.beamsGroup = document.createElementNS(SVG_NS, "g");
      this.svg.append(this.starsGroup, this.ringsGroup, this.beamsGroup);

      this.planetsLayer = document.createElement("div");
      this.planetsLayer.className = "galaxy-planets";

      this.coreBtn = document.createElement("button");
      this.coreBtn.type = "button";
      this.coreBtn.className = "galaxy-core";
      this.coreBtn.title = "Aura 模型星系核心";
      this.coreBtn.innerHTML = `<img src="logo.svg" alt="Aura">`;
      this.coreBtn.onclick = () => this.onCoreClick();

      this.stage.append(this.svg, this.planetsLayer, this.coreBtn);

      if (!this.mini) {
        this.tooltip = document.createElement("div");
        this.tooltip.className = "galaxy-tooltip";
        this.tooltip.hidden = true;

        this.controls = document.createElement("div");
        this.controls.className = "galaxy-controls";
        this.controls.innerHTML = `
          <div class="galaxy-ctrl-group">
            <button type="button" class="galaxy-ctrl-btn is-on" data-act="toggle-motion">旋转中</button>
            <button type="button" class="galaxy-ctrl-btn" data-act="toggle-filter">高亮已接入</button>
          </div>
          <div class="galaxy-ctrl-group">
            <span style="font-size:11px;color:var(--secondary);padding:0 8px;">12 条公司星轨 · 点击任意星球接入</span>
          </div>
        `;
        this.controls.querySelector('[data-act="toggle-motion"]').onclick = (e) => {
          this.paused = !this.paused;
          e.currentTarget.textContent = this.paused ? "已暂停" : "旋转中";
          e.currentTarget.classList.toggle("is-on", !this.paused);
        };
        this.controls.querySelector('[data-act="toggle-filter"]').onclick = (e) => {
          this.onlyConfiguredHighlight = !this.onlyConfiguredHighlight;
          e.currentTarget.classList.toggle("is-on", this.onlyConfiguredHighlight);
          this.syncVisualStates();
        };
        this.stage.append(this.tooltip, this.controls);
      }

      this.container.appendChild(this.stage);
      this.seedStars();
      this.start();
    }

    seedStars() {
      this.starsGroup.innerHTML = "";
      // 确定性星尘坐标，避免重绘闪烁
      const count = this.mini ? 26 : 48;
      for (let i = 0; i < count; i++) {
        const x = ((i * 73 + 19) % 100);
        const y = ((i * 41 + 11) % 100);
        const r = (i % 3 === 0 ? 1.4 : 0.9);
        const dot = document.createElementNS(SVG_NS, "circle");
        dot.setAttribute("class", "galaxy-star");
        dot.setAttribute("cx", x + "%");
        dot.setAttribute("cy", y + "%");
        dot.setAttribute("r", String(r));
        this.starsGroup.appendChild(dot);
      }
    }

    update(hubState, selectedPresetID) {
      const orbitalPresets = (hubState.presets || [])
        .filter(p => p.orbit_index > 0)
        .sort((a, b) => a.orbit_index - b.orbit_index);

      this.configuredMap = new Map();
      (hubState.providers || []).forEach(p => {
        if (!this.configuredMap.has(p.preset_id)) {
          this.configuredMap.set(p.preset_id, p);
        }
      });

      this.activePresetIDs = new Set();
      this.primaryPresetID = "";
      if (hubState.active?.mode === "provider") {
        const prov = (hubState.providers || []).find(p => p.id === hubState.active.provider_id);
        if (prov) {
          this.activePresetIDs.add(prov.preset_id);
          this.primaryPresetID = prov.preset_id;
        }
      } else if (hubState.active?.mode === "route") {
        const rt = (hubState.routes || []).find(r => r.id === hubState.active.route_id);
        if (rt) {
          (rt.targets || []).forEach((t, idx) => {
            const prov = (hubState.providers || []).find(p => p.id === t.provider_id);
            if (prov) {
              this.activePresetIDs.add(prov.preset_id);
              if (idx === 0) this.primaryPresetID = prov.preset_id;
            }
          });
        }
      }

      this.selectedPresetID = selectedPresetID || "";

      const needsRebuild = orbitalPresets.length !== this.presets.length ||
        orbitalPresets.some((p, i) => this.presets[i]?.id !== p.id);
      this.presets = orbitalPresets;
      if (needsRebuild) {
        this.rebuildOrbits();
      }
      this.syncVisualStates();
      this.layoutFrame();
    }

    rebuildOrbits() {
      this.ringsGroup.innerHTML = "";
      this.beamsGroup.innerHTML = "";
      this.planetsLayer.innerHTML = "";
      this.nodes = [];

      const logoSize = this.mini ? 15 : 18;
      this.presets.forEach((preset, idx) => {
        const param = ORBIT_PARAMS[idx % ORBIT_PARAMS.length];

        const ring = document.createElementNS(SVG_NS, "ellipse");
        ring.setAttribute("class", "galaxy-orbit-ring");
        ring.style.setProperty("--ring-color", preset.brand_color);
        this.ringsGroup.appendChild(ring);

        const beam = document.createElementNS(SVG_NS, "path");
        beam.setAttribute("class", "galaxy-beam");
        beam.setAttribute("stroke", preset.brand_color);
        beam.style.display = "none";
        this.beamsGroup.appendChild(beam);

        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "galaxy-planet";
        btn.style.setProperty("--planet-color", preset.brand_color);
        btn.setAttribute("aria-label", `${preset.name}（轨道 #${preset.orbit_index}）`);
        btn.innerHTML = `
          ${window.renderCompanyLogo(preset.id, logoSize)}
          <span class="planet-badge" hidden></span>
          <span class="planet-orbit-tag">${preset.name}</span>
        `;
        btn.onmouseenter = () => {
          this.hoveredPresetID = preset.id;
          this.syncVisualStates();
          this.renderTooltip(preset);
        };
        btn.onmouseleave = () => {
          if (this.hoveredPresetID === preset.id) {
            this.hoveredPresetID = "";
            this.syncVisualStates();
            if (this.tooltip) this.tooltip.hidden = true;
          }
        };
        btn.onclick = () => this.onSelect(preset.id);
        this.planetsLayer.appendChild(btn);

        this.nodes.push({ preset, param, ring, beam, btn });
      });
    }

    renderTooltip(preset) {
      if (!this.tooltip) return;
      const saved = this.configuredMap.get(preset.id);
      const statusText = saved
        ? `已接入 · ${(saved.models || []).length} 个模型${saved.last_latency_ms ? " · " + saved.last_latency_ms + "ms" : ""}`
        : `未配置 · 点击接入 ${preset.protocol.toUpperCase()}`;
      this.tooltip.innerHTML = `
        ${window.renderCompanyLogo(preset.id, 20)}
        <div>
          <strong>${preset.name} · 轨道 #${preset.orbit_index}</strong>
          <small>${statusText}</small>
        </div>
      `;
      this.tooltip.hidden = false;
    }

    syncVisualStates() {
      this.nodes.forEach(({ preset, ring, beam, btn }) => {
        const isConfigured = this.configuredMap.has(preset.id);
        const isActive = this.activePresetIDs.has(preset.id);
        const isPrimary = this.primaryPresetID === preset.id;
        const isSelected = this.selectedPresetID === preset.id;
        const isHovered = this.hoveredPresetID === preset.id;

        ring.classList.toggle("is-configured", isConfigured);
        ring.classList.toggle("is-selected", isSelected);
        ring.classList.toggle("is-hovered", isHovered);

        btn.classList.toggle("is-configured", isConfigured);
        btn.classList.toggle("is-active", isActive);
        btn.classList.toggle("is-selected", isSelected);
        const badge = btn.querySelector(".planet-badge");
        if (badge) badge.hidden = !isConfigured;

        if (isActive) {
          beam.style.display = "";
          beam.classList.toggle("is-primary", isPrimary);
          beam.classList.toggle("is-fallback", !isPrimary);
        } else {
          beam.style.display = "none";
        }
      });
    }

    start() {
      if (this.rafId) return;
      const tick = (now) => {
        if (!this.lastTime) this.lastTime = now;
        const dt = Math.min((now - this.lastTime) / 1000, 0.08);
        this.lastTime = now;
        if (!this.paused && !this.hoveredPresetID && !this.reducedMotion) {
          this.elapsed += dt;
        }
        this.layoutFrame();
        this.rafId = requestAnimationFrame(tick);
      };
      this.rafId = requestAnimationFrame(tick);
    }

    layoutFrame() {
      const rect = this.stage.getBoundingClientRect();
      const w = rect.width;
      const h = rect.height;
      if (w < 40 || h < 40 || this.nodes.length === 0) return;

      this.svg.setAttribute("viewBox", `0 0 ${w} ${h}`);
      const cx = w / 2;
      const cy = h / 2;
      const maxRx = Math.max(84, (w / 2) - (this.mini ? 24 : 34));
      const maxRy = Math.max(66, (h / 2) - (this.mini ? 20 : 46));
      const minRx = this.mini ? 38 : 54;
      const minRy = this.mini ? 26 : 38;
      const count = Math.max(1, this.nodes.length - 1);

      this.nodes.forEach((node, idx) => {
        const t = idx / count;
        // 轻微透视扁率让星系呈立体星盘感，且每条星轨独立不重合
        const rx = minRx + (maxRx - minRx) * t;
        const ry = minRy + (maxRy - minRy) * t;

        node.ring.setAttribute("cx", cx.toFixed(1));
        node.ring.setAttribute("cy", cy.toFixed(1));
        node.ring.setAttribute("rx", rx.toFixed(1));
        node.ring.setAttribute("ry", ry.toFixed(1));

        const angle = node.param.phase + this.elapsed * node.param.speed * node.param.dir;
        const x = cx + Math.cos(angle) * rx;
        const y = cy + Math.sin(angle) * ry;
        const depth = (Math.sin(angle) + 1) / 2; // 0 = 远端, 1 = 近端
        const scale = 0.88 + depth * 0.2;
        const dimmed = this.onlyConfiguredHighlight && !this.configuredMap.has(node.preset.id) && this.selectedPresetID !== node.preset.id;
        const opacity = dimmed ? 0.25 : (0.74 + depth * 0.26);

        node.btn.style.transform = `translate3d(${x.toFixed(1)}px, ${y.toFixed(1)}px, 0) scale(${scale.toFixed(3)})`;
        node.btn.style.opacity = opacity.toFixed(2);
        node.btn.style.zIndex = String(10 + Math.round(depth * 30));

        if (node.beam.style.display !== "none") {
          const midX = (cx + x) / 2 + (y - cy) * 0.14;
          const midY = (cy + y) / 2 - (x - cx) * 0.14;
          node.beam.setAttribute("d", `M ${cx.toFixed(1)} ${cy.toFixed(1)} Q ${midX.toFixed(1)} ${midY.toFixed(1)} ${x.toFixed(1)} ${y.toFixed(1)}`);
        }
      });
    }
  }

  // ==================== Aura 模型中心控制器 ====================
  let hubState = null;
  let activeTab = "galaxy";
  let selectedPresetID = "openai";
  let editingProviderID = "";
  let draftModels = [];
  let draftInputLimits = {};
  let routeDraftTargets = [];
  let homeGalaxy = null;
  let modalGalaxy = null;

  function presetById(id) {
    return (hubState?.presets || []).find(p => p.id === id) || (hubState?.presets || [])[0];
  }

  function providerByPreset(presetId) {
    return (hubState?.providers || []).find(p => p.preset_id === presetId) || null;
  }

  function providerById(id) {
    return (hubState?.providers || []).find(p => p.id === id) || null;
  }

  function getActiveLogoId() {
    if (!hubState) return "aura";
    if (hubState.active?.mode === "route") return hubState.active_preset_id || "route";
    if (hubState.active?.mode === "provider") return hubState.active_preset_id || "custom";
    return "aura";
  }

  function updateComposerModel() {
    if (!hubState) return;
    const button = $("composeModelBtn");
    if (conversationModelTarget || conversationHarnessID !== "builtin") {
      const name = ({ builtin: "Aura", codex: "Codex", "claude-code": "Claude Code" })[conversationHarnessID] || conversationHarnessID;
      const p = providerById(conversationModelTarget?.provider_id);
      button.innerHTML = window.renderCompanyLogo(engineLogo[conversationHarnessID],14) + "<span>" + escapeHTML(name) + "</span>";
      if (conversationModelTarget) button.innerHTML += " · " + window.renderCompanyLogo(p?.preset_id,14) + "<span>" + escapeHTML(conversationModelTarget.model) + "</span>";
      updateEffortModel(p?.protocol || conversationHarnessID, conversationModelTarget?.model || "",
        conversationModelTarget?.model || name + " 默认模型", conversationModelTarget ? null : conversationEffortChoices);
      button.title = "选择执行引擎和模型";
      return;
    }
    const route = hubState.routes?.find(r => r.id === hubState.active?.route_id);
    const primary = hubState.active?.mode === "route" ? route?.targets?.find(t => providerById(t.provider_id)?.enabled) : hubState.active;
    const source = providerById(primary?.provider_id);
    const startup = hubState.active?.mode === "startup";
    const model = startup ? hubState.startup_model_id : primary?.model || source?.default_model;
    updateEffortModel(startup ? "openai" : source?.protocol || "", model || "", model || hubState.active_label || "默认模型");
    button.title = "选择执行引擎和模型";
    button.innerHTML = `${window.renderCompanyLogo(getActiveLogoId(), 14)}<span>${escapeHTML(hubState.active_label || "默认模型")}</span>`;
  }

  function updateToolbarAndComposer() {
    if (!hubState) return;
    const logoId = getActiveLogoId();
    const label = hubState.active_label || "默认模型";
    const isDemo = hubState.active?.mode === "startup";

    const topBtn = $("openSettings");
    if (topBtn) {
      topBtn.title = "内置 Agent 模型设置";
      topBtn.classList.toggle("is-demo", isDemo);
      topBtn.innerHTML = `
        <span class="pill-dot"></span>
        ${window.renderCompanyLogo(logoId, 15)}
        <span class="pill-label">${escapeHTML(label)}</span>
      `;
    }
    updateComposerModel();
    const badge = $("hubSummaryBadge");
    if (badge) {
      badge.textContent = `已接入 ${hubState.configured_count || 0} 家 · ${hubState.total_models || 0} 个模型`;
    }
    const cta = $("homeGalaxyCta");
    if (cta) {
      cta.innerHTML = `${window.renderCompanyLogo(logoId, 14)}<span>当前：${escapeHTML(label)} · 打开 Aura 模型星系</span>`;
    }
    if (homeGalaxy) {
      homeGalaxy.update(hubState, "");
    }
    if (modalGalaxy) {
      modalGalaxy.update(hubState, selectedPresetID);
    }
  }

  function escapeHTML(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  async function refreshHub() {
    try {
      hubState = await api("/api/v1/models/hub");
      updateToolbarAndComposer();
      if ($("modelHubDialog")?.open) {
        renderHubViews();
      }
    } catch (err) {
      if (String(err.message) !== "unauthorized") {
        console.warn("load model hub failed:", err);
      }
    }
  }

  let executionConversationID = "";
  function openModelHub(focusPresetId, tab = "galaxy", conversationID = activeConvId) {
    executionConversationID = conversationID;
    if (focusPresetId) {
      selectedPresetID = focusPresetId;
      const saved = providerByPreset(focusPresetId);
      editingProviderID = saved ? saved.id : focusPresetId;
    } else if (!editingProviderID) {
      editingProviderID = selectedPresetID;
    }
    if (tab !== "providers") subscriptionLogin?.abort();
    activeTab = tab;
    $("modelHubDialog").showModal();
    if (!modalGalaxy) {
      modalGalaxy = new OrbitalGalaxy($("hubGalaxyViewport"), {
        mini: false,
        onSelect: (pid) => {
          selectCompany(pid);
        },
        onCoreClick: () => {
          switchHubTab("routing");
        }
      });
    }
    if (!hubState) {
      refreshHub().then(() => {
        selectCompany(selectedPresetID);
        switchHubTab(activeTab);
      });
    } else {
      selectCompany(selectedPresetID);
      switchHubTab(activeTab);
    }
  }

  function switchHubTab(tab) {
    activeTab = tab;
    document.querySelectorAll(".hub-tab").forEach(btn => {
      btn.classList.toggle("is-active", btn.dataset.tab === tab);
      btn.setAttribute("aria-selected", String(btn.dataset.tab === tab));
    });
    $("hubPaneGalaxy").hidden = tab !== "galaxy";
    $("hubPaneEngines").hidden = tab !== "engines";
    if (tab === "engines") renderEnginesPane();
    $("hubPaneProviders").hidden = tab !== "providers";
    $("hubPaneRouting").hidden = tab !== "routing";
    renderHubViews();
    if (tab === "galaxy" && modalGalaxy) {
      requestAnimationFrame(() => modalGalaxy.layoutFrame());
    }
  }

  function selectCompany(presetId, explicitProviderId = "") {
    selectedPresetID = presetId;
    const saved = explicitProviderId ? providerById(explicitProviderId) : providerByPreset(presetId);
    editingProviderID = saved ? saved.id : presetId;
    draftModels = [...(saved?.models || [])];
    draftInputLimits = saved?.input_limits || {};
    if (modalGalaxy && hubState) {
      modalGalaxy.update(hubState, selectedPresetID);
    }
    renderOrbitStrip();
    renderInspector();
  }

  function renderHubViews() {
    if (!hubState) return;
    updateToolbarAndComposer();
    renderOrbitStrip();
    renderInspector();
    renderProvidersPane();
    renderRoutingPane();
  }

  function renderOrbitStrip() {
    const strip = $("hubOrbitStrip");
    if (!strip || !hubState) return;
    const configuredPresets = new Set((hubState.providers || []).map(p => p.preset_id));
    strip.innerHTML = "";
    (hubState.presets || []).forEach(p => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "orbit-chip" +
        (configuredPresets.has(p.id) ? " is-configured" : "") +
        (selectedPresetID === p.id ? " is-selected" : "");
      btn.style.setProperty("--chip-color", p.brand_color);
      btn.innerHTML = `
        ${window.renderCompanyLogo(p.id, 14)}
        <span>${escapeHTML(p.name)}</span>
        ${configuredPresets.has(p.id) ? '<span class="chip-dot"></span>' : ""}
      `;
      btn.onclick = () => selectCompany(p.id);
      strip.appendChild(btn);
    });
  }

  function renderInspector(feedback = null) {
    const box = $("hubInspector");
    if (!box || !hubState) return;
    const preset = presetById(selectedPresetID) || presetById("custom");
    const saved = providerById(editingProviderID);
    const canEdit = Boolean(hubState.can_manage_secrets);

    const protocol = saved?.protocol || preset.protocol || "openai";
    const baseURL = saved?.base_url || preset.default_base_url || "";
    const defaultModel = saved?.default_model || draftModels[0] || "";
    const providerName = saved?.name || preset.name;
    const keyHint = saved?.has_key ? `已保存 (${saved.key_hint}) · 同地址留空沿用` : (preset.key_placeholder || "sk-...");

    const altEndpointsHTML = (preset.alt_endpoints || []).length > 0
      ? `<div class="hub-endpoint-chips">
          ${preset.alt_endpoints.map(ep => `
            <button type="button" class="mini-chip ${ep.BaseURL === baseURL || ep.base_url === baseURL ? "is-active" : ""}" data-ep="${escapeHTML(ep.base_url)}">${escapeHTML(ep.label)}</button>
          `).join("")}
        </div>`
      : "";

    const isActiveProvider = hubState.active?.mode === "provider" && saved && hubState.active.provider_id === saved.id;

    box.innerHTML = `
      <div class="inspector-head">
        <div class="inspector-logo-box">${window.renderCompanyLogo(preset.id, 26)}</div>
        <div>
          <h3>
            ${escapeHTML(preset.name)}
            ${preset.orbit_index > 0 ? `<span class="orbit-num-tag">星轨 #${preset.orbit_index}</span>` : `<span class="orbit-num-tag">扩展节点</span>`}
            <span class="proto-tag">${escapeHTML(protocol)}</span>
          </h3>
          <p>${escapeHTML(preset.tagline)}</p>
        </div>
      </div>

      ${!canEdit ? `<div class="hub-feedback">当前通过远程设备访问：为保护密钥安全，新增或修改 API 密钥请在运行 Aura 的 Mac 本机进行；你仍可直接切换已接入的模型。</div>` : ""}

      <div class="hub-field">
        <label>显示名称</label>
        <input id="inspName" value="${escapeHTML(providerName)}" ${canEdit ? "" : "disabled"} />
      </div>

      ${preset.id === "custom" ? `
        <div class="hub-field">
          <label>上游协议</label>
          <select id="inspProtocol" ${canEdit ? "" : "disabled"}>
            <option value="openai" ${protocol === "openai" ? "selected" : ""}>OpenAI 兼容 (Chat Completions)</option>
            <option value="anthropic" ${protocol === "anthropic" ? "selected" : ""}>Anthropic 原生 (Messages API)</option>
            <option value="gemini" ${protocol === "gemini" ? "selected" : ""}>Google Gemini 原生 (generateContent)</option>
          </select>
        </div>
      ` : ""}

      <div class="hub-field">
        <label>API 地址</label>
        ${altEndpointsHTML}
        <input id="inspBaseURL" type="url" value="${escapeHTML(baseURL)}" placeholder="https://..." ${canEdit ? "" : "disabled"} />
      </div>

      <div class="hub-field">
        <label>
          <span>API 密钥</span>
          ${preset.key_optional ? `<span style="font-size:11px;color:var(--secondary);font-weight:400;">本机服务可留空</span>` : ""}
        </label>
        <input id="inspAPIKey" type="password" autocomplete="off" placeholder="${escapeHTML(keyHint)}" ${canEdit ? "" : "disabled"} />
      </div>

      <div class="hub-field">
        <label>
          <span>默认模型 ID</span>
          ${saved?.last_latency_ms ? `<span style="font-size:11px;color:var(--green);font-weight:500;">最近延迟 ${saved.last_latency_ms}ms</span>` : ""}
        </label>
        <input id="inspModel" list="hubModelDatalist" value="${escapeHTML(defaultModel)}" placeholder="输入或从下方选择模型 ID" />
        <datalist id="hubModelDatalist">
        </datalist>
        <div class="hub-model-chips" id="catalogChips"></div>
      </div>

      <div class="hub-actions-row">
        ${canEdit && preset.id === "magpie" ? `<button type="button" class="hub-btn" id="inspFindMagpie">查找本机 Magpie</button>` : ""}
        ${canEdit ? `<button type="button" class="hub-btn" id="inspDiscoverBtn">拉取模型目录</button>` : ""}
        ${canEdit ? `<button type="button" class="hub-btn" id="inspTestBtn">测试连通</button>` : ""}
        ${canEdit ? `<button type="button" class="hub-btn primary" id="inspSaveActivateBtn">${isActiveProvider ? "更新当前模型" : "保存并设为当前"}</button>` : ""}
        ${!canEdit && saved ? `<button type="button" class="hub-btn primary" id="inspRemoteSwitchBtn">切换到此模型</button>` : ""}
        ${canEdit && saved ? `<button type="button" class="hub-btn" id="inspSaveOnlyBtn">仅保存</button>` : ""}
        ${canEdit && saved ? `<button type="button" class="hub-btn danger" id="inspDeleteBtn">移除</button>` : ""}
      </div>

      <div class="hub-feedback ${feedback?.kind || ""}" id="inspFeedback">
        ${escapeHTML(feedback?.text || (saved
          ? (isActiveProvider ? "当前正在使用此供应商，修改后将于下一轮对话生效。" : "已保存到 Aura 模型池，可一键切换或加入容灾路由。")
          : "拉取当前接口的模型目录，或输入模型 ID，然后保存。"))}
      </div>
    `;

    box.querySelectorAll("[data-ep]").forEach(btn => {
      btn.onclick = () => {
        const input = $("inspBaseURL");
        if (input && input.value !== btn.dataset.ep) {
          input.value = btn.dataset.ep;
          input.dispatchEvent(new Event("input"));
        }
        box.querySelectorAll("[data-ep]").forEach(b => b.classList.toggle("is-active", b === btn));
      };
    });

    function renderCatalog() {
      const chips = $("catalogChips");
      const field = $("inspModel");
      $("hubModelDatalist").replaceChildren(...draftModels.map(id => new Option(id, id)));
      chips.replaceChildren();
      for (const id of draftModels.slice(0, 14)) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "mini-chip";
        btn.classList.toggle("is-active", field.value === id);
        btn.textContent = id;
        btn.onclick = () => {
          field.value = id;
          renderCatalog();
        };
        chips.appendChild(btn);
      }
    }
    renderCatalog();
    const resetCatalog = () => {
      draftModels = [];
      draftInputLimits = {};
      $("inspModel").value = "";
      renderCatalog();
    };
    $("inspBaseURL").oninput = resetCatalog;
    if ($("inspProtocol")) $("inspProtocol").onchange = resetCatalog;

    const readDraft = () => ({
      id: editingProviderID || preset.id,
      preset_id: preset.id,
      name: ($("inspName")?.value || preset.name).trim(),
      protocol: $("inspProtocol")?.value || protocol,
      base_url: ($("inspBaseURL")?.value || "").trim(),
      api_key: ($("inspAPIKey")?.value || "").trim(),
      default_model: ($("inspModel")?.value || "").trim(),
      input_limits: draftInputLimits,
      models: Array.from(new Set([($("inspModel")?.value || "").trim(), ...draftModels].filter(Boolean)))
    });

    const inspectorFeedback = $("inspFeedback");
    const setFeedback = (kind, text) => {
      if (!inspectorFeedback.isConnected) return;
      inspectorFeedback.className = "hub-feedback " + kind;
      inspectorFeedback.textContent = text;
    };

    const discoverBtn = $("inspDiscoverBtn");
    if (discoverBtn) {
      const findMagpie = $("inspFindMagpie");
      const discover = async (localMagpie) => {
        const d = readDraft();
        discoverBtn.disabled = true;
        if (findMagpie) findMagpie.disabled = true;
        setFeedback("", "正在探测模型目录…");
        try {
          const res = await api("/api/v1/models/discover", {
            method: "POST",
            body: JSON.stringify({
              provider_id: !localMagpie && saved?.base_url === d.base_url && saved.protocol === d.protocol && !d.api_key ? saved.id : "",
              preset_id: d.preset_id,
              protocol: d.protocol,
              base_url: localMagpie ? "" : d.base_url,
              api_key: localMagpie ? "" : d.api_key
            })
          });
          if (!discoverBtn.isConnected || $("inspBaseURL").value.trim() !== d.base_url ||
              ($("inspProtocol")?.value || protocol) !== d.protocol || $("inspAPIKey").value.trim() !== d.api_key) return;
          if (localMagpie && res.base_url !== d.base_url) {
            $("inspBaseURL").value = res.base_url;
            $("inspAPIKey").value = "";
            $("inspModel").value = "";
          }
          draftModels = res.models || [];
          draftInputLimits = res.input_limits || {};
          renderCatalog();
          setFeedback("ok", draftModels.length
            ? `接口返回 ${draftModels.length} 个模型。请选择支持工具调用的模型。`
            : "网关已连接，目录为空。请在模型来源中启用模型后重新拉取。");
        } catch (err) {
          setFeedback("err", extractErr(err));
        } finally {
          discoverBtn.disabled = false;
          if (findMagpie) findMagpie.disabled = false;
        }
      };
      discoverBtn.onclick = () => discover(false);
      if (findMagpie) findMagpie.onclick = () => discover(true);
    }

    const testBtn = $("inspTestBtn");
    if (testBtn) {
      testBtn.onclick = async () => {
        const d = readDraft();
        testBtn.disabled = true;
        setFeedback("", "正在检测接口连通性…");
        try {
          const res = await api("/api/v1/models/test", {
            method: "POST",
            body: JSON.stringify({
              provider_id: saved?.base_url === d.base_url && saved.protocol === d.protocol && !d.api_key ? saved.id : "",
              preset_id: d.preset_id,
              protocol: d.protocol,
              base_url: d.base_url,
              api_key: d.api_key
            })
          });
          setFeedback(res.ok ? "ok" : "err", res.ok ? `✓ ${res.message}（${res.latency_ms}ms）` : `✖ ${res.message}`);

        } catch (err) {
          setFeedback("err", extractErr(err));
        } finally {
          testBtn.disabled = false;
        }
      };
    }

    const saveProvider = async (activate) => {
      const d = readDraft();
      if (!d.default_model) { setFeedback("err", "请选择或输入模型 ID"); return; }
      try {
        const res = await api(`/api/v1/models/providers/${encodeURIComponent(d.id)}`, {
          method: "PUT",
          body: JSON.stringify(d)
        });
        hubState = res.hub;
        editingProviderID = res.provider.id;
        draftModels = res.provider.models || draftModels;
        if (activate) {
          hubState = await api("/api/v1/models/active", {
            method: "PUT",
            body: JSON.stringify({
              mode: "provider",
              provider_id: res.provider.id,
              model: d.default_model || res.provider.default_model
            })
          });
        }
        renderHubViews();
        renderInspector({ kind: "ok", text: activate ? `已切换到 ${d.default_model}` : `已保存 ${res.provider.name}` });
      } catch (err) {
        setFeedback("err", extractErr(err));
      }
    };

    const saveActivateBtn = $("inspSaveActivateBtn");
    if (saveActivateBtn) saveActivateBtn.onclick = () => saveProvider(true);
    const saveOnlyBtn = $("inspSaveOnlyBtn");
    if (saveOnlyBtn) saveOnlyBtn.onclick = () => saveProvider(false);

    const remoteSwitchBtn = $("inspRemoteSwitchBtn");
    if (remoteSwitchBtn && saved) {
      remoteSwitchBtn.onclick = async () => {
        try {
          hubState = await api("/api/v1/models/active", {
            method: "PUT",
            body: JSON.stringify({
              mode: "provider",
              provider_id: saved.id,
              model: ($("inspModel")?.value || saved.default_model).trim()
            })
          });
          renderHubViews();
          renderInspector({ kind: "ok", text: `已切换到 ${saved.name}。` });
        } catch (err) {
          setFeedback("err", extractErr(err));
        }
      };
    }

    const delBtn = $("inspDeleteBtn");
    if (delBtn && saved) {
      delBtn.onclick = async () => {
        try {
          hubState = await api(`/api/v1/models/providers/${encodeURIComponent(saved.id)}`, { method: "DELETE" });
          editingProviderID = preset.id;
          draftModels = [];
          draftInputLimits = {};
          renderHubViews();
        } catch (err) {
          setFeedback("err", extractErr(err));
        }
      };
    }
  }

  // ==================== Tab 2: 模型来源列表（快速上手 + 供应商池） ====================
  const engineLogo = { builtin: "aura", codex: "openai", "claude-code": "anthropic", antigravity: "google" };
  function isCompatibleSource(engine, p) {
    return p.enabled && (engine === "builtin" || (engine === "codex" && p.protocol === "openai") ||
      (engine === "claude-code" && p.supports_claude));
  }

  function providerModels(provider) {
    return new Set([provider.default_model, ...(provider.models || [])].filter(Boolean));
  }

  async function applyExecution(conversationID, engine, target, signal) {
    if (!conversationID) return createConversation(engine, target);
    await api("/api/v1/conversations/" + encodeURIComponent(conversationID) + "/execution", {
      method: "PUT", signal, body: JSON.stringify({ harness_id: engine, model_target: target })
    });
    await loadConversations();
  }

  // 快速切换沿用本会话的引擎和完整配置页的来源规则，不改变全局模型。
  const modelSheet = $("modelSheet");
  // iOS 键盘会缩小可见区域，布局视口和 dvh 此时仍可能保持原高。
  function fitModelSheet() {
    const viewport = window.visualViewport;
    if (!modelSheet.open || !viewport) return;
    modelSheet.style.maxHeight = Math.max(0, viewport.height - 8) + "px";
    modelSheet.style.bottom = Math.max(0, innerHeight - viewport.offsetTop - viewport.height) + "px";
  }
  window.visualViewport?.addEventListener("resize", fitModelSheet);
  window.visualViewport?.addEventListener("scroll", fitModelSheet);

  function openModelSheet() {
    if (!bootReady) return showConnectionNotice("会话尚未加载，请稍后再切换模型。");
    const id = activeConvId;
    const engine = conversationHarnessID;
    const target = conversationModelTarget;
    const choices = $("modelChoices");
    const search = $("modelSearch");
    const status = $("modelChoiceStatus");
    const trigger = $("composeModelBtn");
    const footer = modelSheet.querySelector("footer");
    search.value = "";
    status.hidden = true;
    choices.replaceChildren();
    modelSheet.showModal();
    fitModelSheet();
    function renderChoices() {
      const query = search.value.toLowerCase().trim();
      const list = document.createDocumentFragment();
      function add(logo, name, source, selection) {
        if (!(name + " " + source).toLowerCase().includes(query)) return;
        const row = document.createElement("button");
        const selected = selection ? target?.provider_id === selection.provider_id && target.model === selection.model : !target;
        row.type = "button";
        row.setAttribute("aria-pressed", String(selected));
        row.innerHTML = window.renderCompanyLogo(logo, 22) + "<span><strong></strong><small></small></span>";
        row.querySelector("strong").textContent = name;
        row.querySelector("small").textContent = source;
        row.onclick = async () => {
          if (selected) return modelSheet.close();
          if (id !== activeConvId || engine !== conversationHarnessID) return modelSheet.close();
          modelSheet.setAttribute("aria-busy", "true");
          trigger.disabled = footer.inert = choices.inert = search.disabled = true;
          status.hidden = false;
          status.textContent = "正在切换模型…";
          try {
            await applyExecution(id, engine, selection, AbortSignal.timeout(15000));
          } catch (err) {
            const message = extractErr(err);
            if (modelSheet.open) status.textContent = message;
            else if (activeConvId === id) showConnectionNotice("模型切换未确认：" + message);
            return;
          } finally {
            modelSheet.removeAttribute("aria-busy");
            trigger.disabled = footer.inert = choices.inert = search.disabled = false;
          }
          modelSheet.close();
        };
        list.append(row);
      }
      if (hubState) {
        const native = engine === "builtin";
        add(native ? getActiveLogoId() : engineLogo[engine], native ? "跟随模型星系" : "引擎默认",
          native ? hubState.active_label : engine, null);
        for (const p of hubState.providers || []) {
          if (!isCompatibleSource(engine, p)) continue;
          for (const model of providerModels(p)) add(p.preset_id, model, p.name, {provider_id:p.id, model});
        }
      }
      choices.replaceChildren(list);
      choices.scrollTop = 0;
      status.hidden = !!choices.childElementCount;
      status.textContent = hubState ? "没有匹配的模型" : "暂时无法加载模型，请重新连接后再试。";
    }
    search.oninput = renderChoices;
    if (hubState) renderChoices();
    else refreshHub().then(() => {
      if (modelSheet.open && search.oninput === renderChoices) renderChoices();
    });
  }

  let pairObserver;
  async function renderEnginesPane() {
    pairObserver?.disconnect();
    const pane = $("hubPaneEngines");
    const content = document.createElement("div");
    content.className = "pair-content";
    pane.replaceChildren(content);
    const conversationID = executionConversationID;
    const savedEngine = conversationID ? conversationHarnessID : "builtin";
    const savedTarget = conversationID ? conversationModelTarget : null;
    content.innerHTML = `<h3>${conversationID ? "当前对话配置" : "新建对话"}</h3>
      <div class="pair-board">
        <section><h4>执行引擎</h4><div class="pair-engines"></div></section>
        <section><h4>模型来源</h4><div class="pair-sources"></div></section>
        <svg class="pair-wire" aria-hidden="true"><defs>
          <linearGradient id="pairSpectrum" gradientUnits="userSpaceOnUse"><stop stop-color="#7c8fff"/><stop offset=".52" stop-color="#ac85ec"/><stop offset="1" stop-color="#52bba5"/></linearGradient>
        </defs><path class="wire-orbit"/><path class="wire-glow"/><path class="wire-line"/><path class="wire-star"/></svg>
      </div><div class="pair-footer"><label hidden>模型<select aria-label="会话模型"></select></label>
      <button type="button" class="hub-btn primary" disabled>${conversationID ? "应用到当前对话" : "创建对话"}</button></div><p role="status" class="pair-status"></p>`;
    const board = content.querySelector(".pair-board");
    const engines = content.querySelector(".pair-engines");
    const sources = content.querySelector(".pair-sources");
    const select = content.querySelector("select");
    const submit = content.querySelector(".pair-footer button");
    const status = content.querySelector('[role="status"]');
    status.textContent = "正在检测引擎…";
    try {
      const { harnesses } = await api("/api/v1/harnesses");
      if (!content.isConnected) return;
      let engine = harnesses.find(e => e.id === savedEngine);
      let provider = providerById(savedTarget?.provider_id);
      function drawWire() {
        const a = engines.querySelector('[aria-pressed="true"]')?.getBoundingClientRect();
        const b = sources.querySelector('[aria-pressed="true"]')?.getBoundingClientRect();
        if (!a || !b || !board.offsetWidth) return;
        const bounds = board.getBoundingClientRect();
        const x = a.right - bounds.left - 2, y = a.top + a.height / 2 - bounds.top;
        const u = b.left - bounds.left + 2, v = b.top + b.height / 2 - bounds.top;
        const mid = (x + u) / 2, cy = (y + v) / 2;
        const gradient = board.querySelector("linearGradient");
        gradient.setAttribute("x1", x);
        gradient.setAttribute("x2", u);
        const arc = Math.min(19, (u - x) * .32);
        const path = `M${x} ${y} C${mid} ${y-arc},${mid} ${v+arc},${u} ${v}`;
        board.querySelector(".wire-orbit").setAttribute("d", `M${x} ${y} C${mid} ${y+arc},${mid} ${v-arc},${u} ${v}`);
        board.querySelector(".wire-glow").setAttribute("d", path);
        board.querySelector(".wire-line").setAttribute("d", path);
        board.querySelector(".wire-star").setAttribute("d", `M${mid} ${cy-5}q1 4 5 5q-4 1 -5 5q-1 -4 -5 -5q4 -1 5 -5Z`);
      }
      function choice(list, logo, name, hint, action) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "pair-choice";
        btn.innerHTML = window.renderCompanyLogo(logo, 24) + "<span><strong></strong><small></small></span>";
        btn.querySelector("strong").textContent = name;
        btn.querySelector("small").textContent = hint;
        list.append(btn);
        btn.onclick = () => action(btn);
        return btn;
      }
      function mark(list, selected) {
        for (const btn of list.children) btn.setAttribute("aria-pressed", String(btn === selected));
      }
      function selectSource(p, btn) {
        provider = p;
        mark(sources, btn);
        select.replaceChildren();
        if (p) {
          for (const id of providerModels(p)) select.add(new Option(id, id));
        }
        select.parentElement.hidden = !p;
        submit.disabled = !engine.available || (!!p && !select.value);
        drawWire();
      }
      function selectEngine(e, btn) {
        const previous = provider?.id;
        const previousModel = select.value || savedTarget?.model;
        engine = e;
        mark(engines, btn);
        sources.replaceChildren();
        const native = e.id === "builtin";
        const fallback = choice(sources, native ? getActiveLogoId() : engineLogo[e.id],
          native ? "跟随模型星系" : "引擎默认", native ? hubState.active_label : e.name + " 配置", b => selectSource(null, b));
        let keep = null;
        for (const p of hubState.providers || []) {
          if (!isCompatibleSource(e.id, p)) continue;
          const b = choice(sources, p.preset_id, p.name, e.id === "codex" ? "需要 Responses 接口" : p.default_model, b => selectSource(p,b));
          if (p.id === previous) keep = { p, b };
        }
        selectSource(keep?.p || null, keep?.b || fallback);
        if (keep && [...select.options].some(o => o.value === previousModel)) select.value = previousModel;
        submit.disabled = !e.available || (!!provider && !select.value);
        submit.setAttribute("aria-label", conversationID ? "应用到当前对话" : "使用 " + e.name + " 新建对话");
        status.textContent = "";
      }
      for (const e of harnesses) {
        const b = choice(engines, engineLogo[e.id], e.name, e.available ? ({ builtin: "内置 Agent", codex: "App Server", "claude-code": "Agent SDK · ACP" }[e.id] || e.protocol) : "暂不可用", b => selectEngine(e,b));
        b.disabled = !e.available;
        b.title = e.status_reason;
        if (e === engine) selectEngine(e,b);
        else b.setAttribute("aria-pressed","false");
      }
      pairObserver = new ResizeObserver(drawWire);
      pairObserver.observe(board);
      pairObserver.observe(sources);
      submit.onclick = async () => {
        submit.disabled = true;
        board.inert = select.disabled = true;
        try {
          const target = provider ? { provider_id: provider.id, model: select.value } : null;
          await applyExecution(conversationID, engine.id, target);
          $("modelHubDialog").close();
        } catch (err) {
          status.textContent = extractErr(err);
        } finally {
          board.inert = select.disabled = submit.disabled = false;
        }
      };
    } catch (err) { status.textContent = extractErr(err); }
  }

  let subscriptionLogin;
  let subscriptionMessage = "";
  let savingDevelopment = false;

  function paintSubscription() {
    if (!$("subscriptionInfo")) return;
    const pending = !!subscriptionLogin;
    const available = !!magpieStatus?.bundled;
    $("subscriptionInfo").textContent = pending
      ? "请在本机浏览器完成授权。关闭面板或切换标签会取消等待。"
      : subscriptionMessage || (available ? "授权由本机 Magpie 处理，完成后自动同步模型。" :
        "授权由本机 Magpie 处理。请使用完整发行包，或在 Magpie 中登录后同步模型。");
    $("loginCodex").disabled = pending || !available || magpieBusy;
    $("loginClaude").disabled = $("loginCodex").disabled || !$("claudeRisk").checked;
    $("claudeRisk").disabled = pending;
    $("cancelLogin").hidden = !pending;
  }

  async function loginSubscription(provider) {
    if (subscriptionLogin || magpieBusy) return;
    const controller = new AbortController();
    subscriptionLogin = controller;
    clearTimeout(magpieTimer);
    paintMagpie();
    $("cancelLogin").focus({preventScroll:true});
    let authorized = false;
    try {
      await api("/api/v1/models/magpie/login/" + provider, {
        method:"POST", signal:controller.signal,
        body:JSON.stringify({accept_risk:provider === "claude" && $("claudeRisk").checked})
      });
      authorized = true;
      subscriptionMessage = "授权完成。若未看到模型，请在 Magpie 中启用相应来源后同步。";
    } catch (err) {
      subscriptionMessage = controller.signal.aborted ? "已停止等待。若已完成登录，可手动同步模型。" : extractErr(err);
    } finally {
      subscriptionLogin = null;
      if ($("claudeRisk")) $("claudeRisk").checked = false;
      paintMagpie();
      await updateMagpie(authorized ? "POST" : "GET");
      if (activeTab === "providers" && $("modelHubDialog").open && $("subscriptionPanel")?.open) {
        $("subscriptionInfo").focus({preventScroll:true});
      }
    }
  }

  function bindDevelopmentModels(draft) {
    const choices = {codex:$("developmentCodex"),claude:$("developmentClaude")};
    const save = $("saveDevelopment");
    const status = $("developmentInfo");
    const models = draft || hubState.development;
    for (const [role,select] of Object.entries(choices)) {
      select.add(new Option("沿用引擎默认配置",""));
      select.disabled = savingDevelopment;
      for (const p of hubState.providers || []) {
        if (!isCompatibleSource(role === "codex" ? "codex" : "claude-code",p)) continue;
        for (const model of providerModels(p)) {
          select.add(new Option(p.name + " · " + model, JSON.stringify({provider_id:p.id,model})));
        }
      }
      const target = models?.[role];
      if (target?.provider_id) {
        const value = JSON.stringify(target);
        select.value = value;
        if (select.selectedIndex < 0) {
          select.add(new Option("已失效 · " + target.model,value,false,true));
          status.textContent = "已选来源不可用，请重新选择或恢复引擎默认配置。";
        }
      }
      select.onchange = () => { status.textContent = "尚未保存"; };
    }
    save.disabled = savingDevelopment;
    save.onclick = async () => {
      if (savingDevelopment) return;
      const body = JSON.stringify(readDevelopmentModels());
      savingDevelopment = save.disabled = choices.codex.disabled = choices.claude.disabled = true;
      status.textContent = "正在保存…";
      try {
        const saved = await api("/api/v1/models/development",{method:"PUT",body});
        if (!$("developmentInfo")) return;
        hubState.development = saved;
        $("developmentInfo").textContent = "已保存，下次运行 aura develop 时生效。";
      } catch (err) {
        if ($("developmentInfo")) $("developmentInfo").textContent = extractErr(err);
      } finally {
        savingDevelopment = false;
        if ($("saveDevelopment")) $("saveDevelopment").disabled = $("developmentCodex").disabled = $("developmentClaude").disabled = false;
      }
    };
  }

  function readDevelopmentModels() {
    const read = select => select.value ? JSON.parse(select.value) : {provider_id:"",model:""};
    return {codex:read($("developmentCodex")),claude:read($("developmentClaude"))};
  }

  let magpieBusy = false;
  let magpieStatus;
  let magpieMessage = "";
  let magpieTimer;

  function paintMagpie() {
    const panel = $("magpieGateway");
    if (!panel) return;
    const state = magpieStatus;
    const connect = $("connectMagpie");
    const stop = $("stopMagpie");
    const label = $("magpieState");
    label.classList.toggle("ok", !!state?.online);
    label.textContent = !state ? "未连接" : state.online
      ? (state.managed ? "内置网关运行中" : state.provider_id ? "复用本机实例" : "已检测到本机实例")
      : state.bundled ? "内置网关待启动" : "未检测到网关";
    $("magpieInfo").textContent = magpieMessage || (state?.provider_id
      ? `已同步 ${state.model_count} 个模型` + (state.online ? " · 在下方选择并启用" : " · 当前离线")
      : "优先复用本机网关，连接后保留当前模型");
    $("magpieVersion").textContent = state?.version ? "v" + state.version : "";
    stop.hidden = !state?.managed;
    paintSubscription();
    connect.disabled = stop.disabled = magpieBusy || !!subscriptionLogin;
    connect.textContent = state?.online && (state.provider_id || state.empty) ? "同步模型" : "连接 Magpie";
  }

  async function updateMagpie(method = "GET") {
    if (subscriptionLogin || magpieBusy || !$("magpieGateway") || activeTab !== "providers" || !$("modelHubDialog").open) return;
    clearTimeout(magpieTimer);
    magpieBusy = true;
    const focus = method !== "GET" && $("magpieGateway").contains(document.activeElement);
    if (method !== "GET") magpieMessage = method === "POST" ? "正在连接并同步模型…" : "正在停止内置网关…";
    paintMagpie();
    try {
      const state = await api("/api/v1/models/magpie", {method});
      if (method !== "GET" || state.online !== magpieStatus?.online) magpieMessage = "";
      magpieStatus = state;
      if (state.empty) magpieMessage = "目录为空，请在 Magpie 中启用模型后重新同步。已保存的模型不变。";
      const changed = state.provider_id && state.updated_at !== providerById(state.provider_id)?.updated_at;
      if (!state.empty && (method === "POST" || changed)) {
        magpieMessage = "";
        hubState = await api("/api/v1/models/hub");
        updateToolbarAndComposer();
        if (activeTab === "providers" && $("modelHubDialog").open) renderHubViews();
      }
    } catch (err) {
      if (method === "GET") magpieStatus = null;
      magpieMessage = extractErr(err);
    } finally {
      magpieBusy = false;
      paintMagpie();
      if (activeTab === "providers" && $("modelHubDialog").open && $("magpieGateway")) {
        if (focus && (document.activeElement === document.body || document.activeElement === $("modelHubDialog"))) {
          $("connectMagpie").focus({preventScroll:true});
        }
        magpieTimer = setTimeout(updateMagpie, 10000);
      }
    }
  }


  function renderProvidersPane() {
    const pane = $("hubPaneProviders");
    if (!pane || !hubState) return;
    const providers = hubState.providers || [];
    const routes = hubState.routes || [];
    const keepDraft = activeTab === "providers" && $("developmentPanel")?.open;
    const draft = keepDraft && readDevelopmentModels();
    const keepLogin = activeTab === "providers" && $("subscriptionPanel")?.open;
    const step1Done = providers.length > 0;
    const step2Done = routes.length > 0;
    const isStartupActive = hubState.active?.mode === "startup";

    pane.innerHTML = `
      <div class="hub-scroll-pane">
        ${hubState.can_manage_local ? `<section class="magpie-gateway" id="magpieGateway" aria-label="Magpie 网关">
          ${window.renderCompanyLogo("magpie", 28)}
          <div class="qs-body">
            <div class="magpie-heading"><strong>Magpie</strong><small id="magpieVersion"></small><span class="status-chip" id="magpieState"></span></div>
            <p id="magpieInfo" role="status"></p>
          </div>
          <div class="magpie-actions">
            <button type="button" class="hub-btn" id="stopMagpie" hidden>停止内置网关</button>
            <button type="button" class="hub-btn primary" id="connectMagpie">连接 Magpie</button>
          </div>
          <details class="local-model-settings" id="subscriptionPanel">
            <summary>订阅授权</summary>
            <p id="subscriptionInfo" role="status" tabindex="-1"></p>
            <div class="magpie-actions">
              <button type="button" class="hub-btn" id="loginCodex">授权 ChatGPT</button>
              <button type="button" class="hub-btn" id="loginClaude">授权 Claude</button>
              <button type="button" class="hub-btn" id="cancelLogin" hidden>取消授权</button>
            </div>
            <label><input type="checkbox" id="claudeRisk"> 我已了解通过第三方使用 Claude 订阅可能导致账号被限制或停用。</label>
            <p>浏览器未打开或需要粘贴回调时，请先取消，再在本机终端运行 <code>aura subscription login codex</code> 或 <code>aura subscription login claude</code>。</p>
          </details>
          <details class="local-model-settings" id="developmentPanel">
            <summary>开发与评审模型</summary>
            <p>仅用于本机 aura develop。Codex 需要 Responses 接口，Claude Code 需要 Messages 接口。当前对话保持不变。</p>
            <div class="development-models">
              <div class="hub-field"><label for="developmentCodex">Codex 开发</label><select id="developmentCodex"></select></div>
              <div class="hub-field"><label for="developmentClaude">Claude Code 评审</label><select id="developmentClaude"></select></div>
            </div>
            <div class="magpie-actions"><button type="button" class="hub-btn" id="saveDevelopment">保存协作配置</button><span id="developmentInfo" role="status"></span></div>
          </details>
        </section>` : ""}
        <div class="quickstart-card">
          <div class="quickstart-head">
            <span>快速上手 · 已完成 ${(step1Done ? 1 : 0) + (step2Done ? 1 : 0)}/2</span>
            <span style="font-size:12px;color:var(--secondary);font-weight:400;">Aura 原生多协议直连（OpenAI / Anthropic / Gemini）</span>
          </div>
          <div class="qs-step">
            <span class="qs-badge ${step1Done ? "done" : ""}">${step1Done ? "✓" : "1"}</span>
            <div class="qs-body">
              <strong>添加模型来源</strong>
              <p>${step1Done ? `已接入 ${providers.length} 家供应商，共 ${hubState.total_models} 个模型可用` : "在星系视图或下方点击任意 AI 公司，填入密钥即可秒级接入"}</p>
            </div>
            <button type="button" class="hub-btn" id="qsGotoGalaxy">从星系接入</button>
          </div>
          <div class="qs-step">
            <span class="qs-badge ${step2Done ? "done" : ""}">${step2Done ? "✓" : "2"}</span>
            <div class="qs-body">
              <strong>设置容灾路由（可选）</strong>
              <p>路由组把每个请求发给合适的模型，一个模型限流或出错时自动交给下一个</p>
            </div>
            <div style="display:flex;gap:6px;flex-wrap:wrap;">
              ${providers.length >= 1 && hubState.can_manage_secrets ? `<button type="button" class="hub-btn accent" id="qsAutoBudgetBtn">添加「便宜优先」</button>` : ""}
              <button type="button" class="hub-btn" id="qsOpenRoutingBtn">打开路由组</button>
            </div>
          </div>
        </div>

        <div style="display:flex;align-items:center;justify-content:space-between;gap:8px;flex-wrap:wrap;">
          <strong style="font-size:14px;">已接入的模型来源（${providers.length}）</strong>
          <div style="display:flex;gap:8px;">
            <button type="button" class="hub-btn ${isStartupActive ? "primary" : ""}" id="useStartupBtn">
              ${isStartupActive ? "✓ 当前：启动默认模式" : "切回启动默认模式"}
            </button>
            ${hubState.can_manage_secrets ? `<button type="button" class="hub-btn" id="addCustomProviderBtn">+ 自定义接口 / 本机网关</button>` : ""}
          </div>
        </div>

        <div class="provider-grid" id="configuredProviderGrid">
          ${providers.length === 0 ? `<div class="hub-feedback" style="grid-column:1/-1;">还没有保存任何模型来源。点击上方「从星系接入」或在下方选择一个公司图标开始。</div>` : ""}
          ${providers.map(p => {
            const isAct = hubState.active?.mode === "provider" && hubState.active.provider_id === p.id;
            const currentModel = isAct ? (hubState.active.model || p.default_model) : p.default_model;
            return `
              <div class="provider-card ${isAct ? "is-active" : ""}" data-pid="${escapeHTML(p.id)}">
                <div class="provider-card-top">
                  ${window.renderCompanyLogo(p.preset_id, 24)}
                  <div class="provider-card-meta">
                    <strong>${escapeHTML(p.name)}</strong>
                    <small>${escapeHTML(p.base_url)}</small>
                  </div>
                  <span class="status-chip ${p.last_status === "ok" ? "ok" : ""}">
                    ${p.last_latency_ms ? p.last_latency_ms + "ms" : escapeHTML(p.protocol)}
                  </span>
                </div>
                <div style="display:flex;gap:6px;align-items:center;">
                  <select class="provider-model-sel" data-pid="${escapeHTML(p.id)}" style="flex:1;padding:6px 8px;border-radius:8px;border:1px solid var(--border);background:var(--input);font-size:12px;">
                    ${(p.models || [p.default_model]).filter(Boolean).map(m => `<option value="${escapeHTML(m)}" ${m === currentModel ? "selected" : ""}>${escapeHTML(m)}</option>`).join("")}
                  </select>
                  <button type="button" class="hub-btn ${isAct ? "primary" : ""}" data-activate-pid="${escapeHTML(p.id)}">${isAct ? "使用中" : "启用"}</button>
                  <button type="button" class="hub-btn" data-edit-preset="${escapeHTML(p.preset_id)}" data-edit-pid="${escapeHTML(p.id)}">配置</button>
                </div>
              </div>
            `;
          }).join("")}
        </div>

        <strong style="font-size:14px;margin-top:4px;">全部支持公司（点击直达配置）</strong>
        <div class="hub-endpoint-chips">
          ${(hubState.presets || []).map(p => `
            <button type="button" class="orbit-chip" style="--chip-color:${p.brand_color}" data-quick-preset="${escapeHTML(p.id)}">
              ${window.renderCompanyLogo(p.id, 15)}
              <span>${escapeHTML(p.name)}</span>
            </button>
          `).join("")}
        </div>
      </div>
    `;

    if ($("magpieGateway")) {
      $("subscriptionPanel").open = !!keepLogin;
      $("developmentPanel").open = !!keepDraft;
      bindDevelopmentModels(draft);
      $("loginCodex").onclick = () => loginSubscription("codex");
      $("loginClaude").onclick = () => loginSubscription("claude");
      $("claudeRisk").onchange = paintSubscription;
      $("cancelLogin").onclick = () => subscriptionLogin?.abort();
      $("subscriptionPanel").ontoggle = event => {
        if (!event.target.open && event.target.isConnected) subscriptionLogin?.abort();
      };
      $("connectMagpie").onclick = () => updateMagpie("POST");
      $("stopMagpie").onclick = () => updateMagpie("DELETE");
      paintMagpie();
      updateMagpie();
    }
    const gotoGalaxy = $("qsGotoGalaxy");
    if (gotoGalaxy) gotoGalaxy.onclick = () => switchHubTab("galaxy");
    const openRouting = $("qsOpenRoutingBtn");
    if (openRouting) openRouting.onclick = () => switchHubTab("routing");
    const autoBudget = $("qsAutoBudgetBtn");
    if (autoBudget) autoBudget.onclick = () => createSmartBudgetRoute();
    const useStartup = $("useStartupBtn");
    if (useStartup) {
      useStartup.onclick = async () => {
        hubState = await api("/api/v1/models/active", { method: "PUT", body: JSON.stringify({ mode: "startup" }) });
        renderHubViews();
      };
    }
    const addCustom = $("addCustomProviderBtn");
    if (addCustom) {
      addCustom.onclick = () => {
        selectedPresetID = "custom";
        editingProviderID = "custom-" + Date.now().toString(36).slice(-4);
        draftModels = [];
        draftInputLimits = {};
        switchHubTab("galaxy");
      };
    }

    pane.querySelectorAll("[data-activate-pid]").forEach(btn => {
      btn.onclick = async () => {
        const pid = btn.dataset.activatePid;
        const sel = pane.querySelector(`.provider-model-sel[data-pid="${CSS.escape(pid)}"]`);
        hubState = await api("/api/v1/models/active", {
          method: "PUT",
          body: JSON.stringify({ mode: "provider", provider_id: pid, model: sel?.value || "" })
        });
        renderHubViews();
      };
    });

    pane.querySelectorAll("[data-edit-pid]").forEach(btn => {
      btn.onclick = () => {
        selectCompany(btn.dataset.editPreset, btn.dataset.editPid);
        switchHubTab("galaxy");
      };
    });

    pane.querySelectorAll("[data-quick-preset]").forEach(btn => {
      btn.onclick = () => {
        selectCompany(btn.dataset.quickPreset);
        switchHubTab("galaxy");
      };
    });
  }

  // ==================== Tab 3: 自动容灾路由组 ====================
  async function createSmartBudgetRoute() {
    const providers = hubState?.providers || [];
    if (providers.length === 0) return;

    // 本地模型与经济型供应商优先，同一优先级沿用配置顺序。
    const scored = [];
    providers.forEach(p => {
      const model = p.default_model || (p.models || [])[0];
      if (!model) return;
      const tier = presetById(p.preset_id)?.model_tiers?.[model];
      let score = 20;
      if (p.preset_id === "ollama" || p.preset_id === "deepseek" || tier === "fast") score = 10;
      else if (tier === "coding") score = 25;
      else if (tier === "flagship" || tier === "reasoning") score = 40;
      scored.push({ provider_id: p.id, model, score });
    });
    scored.sort((a, b) => a.score - b.score);
    const targets = scored.map(({ provider_id, model }) => ({ provider_id, model }));
    if (targets.length === 0) return;

    const res = await api("/api/v1/models/routes/budget-first", {
      method: "PUT",
      body: JSON.stringify({
        id: "budget-first",
        name: "便宜优先 · 自动容灾",
        description: "优先使用本地和经济型模型，再尝试其他候选模型",
        strategy: "budget_first",
        targets
      })
    });
    hubState = res.hub;
    hubState = await api("/api/v1/models/active", {
      method: "PUT",
      body: JSON.stringify({ mode: "route", route_id: "budget-first" })
    });
    switchHubTab("routing");
  }

  function renderRoutingPane() {
    const pane = $("hubPaneRouting");
    if (!pane || !hubState) return;
    const providers = hubState.providers || [];
    const routes = hubState.routes || [];
    const canEdit = Boolean(hubState.can_manage_secrets);

    if (routeDraftTargets.length === 0 && providers.length > 0) {
      routeDraftTargets = providers.slice(0, Math.min(3, providers.length)).map(p => ({
        provider_id: p.id,
        model: p.default_model || (p.models || [])[0] || ""
      }));
    }

    const last = hubState.last_routing;
    const lastBanner = last?.provider_id
      ? `<div class="hub-feedback ok">最近一次成功路由：<strong>${escapeHTML(last.provider_id)} / ${escapeHTML(last.model)}</strong>${last.used_fallback ? `（已自动触发第 ${last.attempts} 顺位容灾兜底）` : "（主节点直通）"}</div>`
      : "";

    pane.innerHTML = `
      <div class="hub-scroll-pane">
        <div style="display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap;">
          <div>
            <strong style="font-size:15px;">容灾路由组（自动 Failover）</strong>
            <p style="font-size:12px;color:var(--secondary);margin-top:2px;">按顺序调用候选模型；任一供应商限流、额度耗尽或超时时，自动无缝切换到下一顺位，并在星系中点亮多条光束。</p>
          </div>
          ${canEdit && providers.length > 0 ? `<button type="button" class="hub-btn accent" id="rtQuickBudgetBtn">⚡ 一键生成「便宜优先」</button>` : ""}
        </div>

        ${lastBanner}

        ${routes.length === 0 ? `<div class="hub-feedback">暂未创建路由组。先在「星系视图」接入 1–2 个供应商，再点右上角一键生成容灾路由。</div>` : ""}

        ${routes.map(rt => {
          const isAct = hubState.active?.mode === "route" && hubState.active.route_id === rt.id;
          return `
            <div class="route-card ${isAct ? "is-active" : ""}">
              <div style="display:flex;align-items:center;justify-content:space-between;gap:8px;">
                <div>
                  <strong style="font-size:14px;">${escapeHTML(rt.name)}</strong>
                  ${rt.description ? `<p style="font-size:12px;color:var(--secondary);margin-top:2px;">${escapeHTML(rt.description)}</p>` : ""}
                </div>
                <div style="display:flex;gap:6px;">
                  <button type="button" class="hub-btn ${isAct ? "primary" : ""}" data-act-route="${escapeHTML(rt.id)}">${isAct ? "✓ 路由生效中" : "启用路由"}</button>
                  ${canEdit ? `<button type="button" class="hub-btn danger" data-del-route="${escapeHTML(rt.id)}">删除</button>` : ""}
                </div>
              </div>
              <div class="route-chain">
                ${(rt.targets || []).map((t, idx) => {
                  const p = providerById(t.provider_id);
                  const logo = window.renderCompanyLogo(p?.preset_id || "custom", 15);
                  return `${idx > 0 ? '<span class="route-arrow">→ 容灾 →</span>' : ""}
                    <span class="route-node">${logo}<span>${escapeHTML(p?.name || t.provider_id)} · ${escapeHTML(t.model)}</span></span>`;
                }).join("")}
              </div>
            </div>
          `;
        }).join("")}

        ${canEdit && providers.length > 0 ? `
          <div class="route-builder">
            <strong style="font-size:13px;">自定义容灾路由链</strong>
            <div class="hub-field">
              <label>路由组名称</label>
              <input id="rtNameInput" placeholder="例如：主力编程容灾链" value="主力容灾路由" />
            </div>
            <div id="rtTargetsBox" style="display:grid;gap:8px;">
              ${routeDraftTargets.map((t, idx) => {
                const p = providerById(t.provider_id) || providers[0];
                const models = p?.models?.length ? p.models : [t.model || p?.default_model || ""];
                return `
                  <div class="route-target-row" data-ridx="${idx}">
                    <select class="rt-prov-sel" data-ridx="${idx}" style="padding:7px 8px;border-radius:8px;border:1px solid var(--border);background:var(--input);font-size:12px;">
                      ${providers.map(opt => `<option value="${escapeHTML(opt.id)}" ${opt.id === p.id ? "selected" : ""}>${escapeHTML(opt.name)}</option>`).join("")}
                    </select>
                    <input class="rt-model-inp" data-ridx="${idx}" value="${escapeHTML(t.model || models[0] || "")}" placeholder="模型 ID" style="padding:7px 8px;border-radius:8px;border:1px solid var(--border);background:var(--input);font-size:12px;" />
                    <button type="button" class="hub-btn danger rt-rm-btn" data-ridx="${idx}">移除</button>
                  </div>
                `;
              }).join("")}
            </div>
            <div class="hub-actions-row">
              <button type="button" class="hub-btn" id="rtAddNodeBtn">+ 增加顺位节点</button>
              <button type="button" class="hub-btn primary" id="rtSaveBtn">保存并启用路由</button>
            </div>
          </div>
        ` : ""}
      </div>
    `;

    const quickBtn = $("rtQuickBudgetBtn");
    if (quickBtn) quickBtn.onclick = () => createSmartBudgetRoute();

    pane.querySelectorAll("[data-act-route]").forEach(btn => {
      btn.onclick = async () => {
        hubState = await api("/api/v1/models/active", {
          method: "PUT",
          body: JSON.stringify({ mode: "route", route_id: btn.dataset.actRoute })
        });
        renderHubViews();
      };
    });

    pane.querySelectorAll("[data-del-route]").forEach(btn => {
      btn.onclick = async () => {
        hubState = await api(`/api/v1/models/routes/${encodeURIComponent(btn.dataset.delRoute)}`, { method: "DELETE" });
        renderHubViews();
      };
    });

    pane.querySelectorAll(".rt-prov-sel").forEach(sel => {
      sel.onchange = () => {
        const idx = Number(sel.dataset.ridx);
        const p = providerById(sel.value);
        routeDraftTargets[idx] = { provider_id: sel.value, model: p?.default_model || (p?.models || [])[0] || "" };
        renderRoutingPane();
      };
    });

    pane.querySelectorAll(".rt-model-inp").forEach(inp => {
      inp.oninput = () => {
        const idx = Number(inp.dataset.ridx);
        if (routeDraftTargets[idx]) routeDraftTargets[idx].model = inp.value;
      };
    });

    pane.querySelectorAll(".rt-rm-btn").forEach(btn => {
      btn.onclick = () => {
        routeDraftTargets.splice(Number(btn.dataset.ridx), 1);
        renderRoutingPane();
      };
    });

    const addNodeBtn = $("rtAddNodeBtn");
    if (addNodeBtn) {
      addNodeBtn.onclick = () => {
        const nextP = providers[routeDraftTargets.length % providers.length];
        routeDraftTargets.push({ provider_id: nextP.id, model: nextP.default_model || (nextP.models || [])[0] || "" });
        renderRoutingPane();
      };
    }

    const saveRouteBtn = $("rtSaveBtn");
    if (saveRouteBtn) {
      saveRouteBtn.onclick = async () => {
        const name = ($("rtNameInput")?.value || "自定义路由").trim();
        const id = "route-" + Date.now().toString(36).slice(-5);
        const targets = routeDraftTargets.filter(t => t.provider_id && t.model.trim()).map(t => ({
          provider_id: t.provider_id,
          model: t.model.trim()
        }));
        if (targets.length === 0) return;
        const res = await api(`/api/v1/models/routes/${encodeURIComponent(id)}`, {
          method: "PUT",
          body: JSON.stringify({ id, name, strategy: "failover", targets })
        });
        hubState = res.hub;
        hubState = await api("/api/v1/models/active", {
          method: "PUT",
          body: JSON.stringify({ mode: "route", route_id: id })
        });
        renderHubViews();
      };
    }
  }

  function extractErr(err) {
    const raw = String(err?.message || err || "操作失败");
    try {
      const parsed = JSON.parse(raw);
      if (parsed?.error) return parsed.error;
    } catch {}
    return raw;
  }

  // ==================== 启动绑定 ====================
  function initModelHubUI() {
    const homeMount = $("homeGalaxyMount");
    if (homeMount) {
      homeGalaxy = new OrbitalGalaxy(homeMount, {
        mini: true,
        onSelect: (pid) => openModelHub(pid, "galaxy"),
        onCoreClick: () => openModelHub("", "galaxy")
      });
    }

    $("new").onclick = () => openModelHub("", "engines", "");
    const openBtn = $("openSettings");
    if (openBtn) openBtn.onclick = () => openModelHub("", "galaxy");
    const composeBtn = $("composeModelBtn");
    if (composeBtn) composeBtn.onclick = () => narrow.matches ? openModelSheet() : openModelHub("", "engines");
    $("closeModelSheet").onclick = () => modelSheet.close();
    for (const button of modelSheet.querySelectorAll("[data-view]")) {
      button.onclick = () => {
        modelSheet.close();
        openModelHub("", button.dataset.view);
      };
    }
    const homeCta = $("homeGalaxyCta");
    if (homeCta) homeCta.onclick = () => openModelHub("", "galaxy");
    const closeBtn = $("closeModelHub");
    if (closeBtn) closeBtn.onclick = () => $("modelHubDialog").close();

    document.querySelectorAll(".hub-tab").forEach(btn => {
      btn.onclick = () => switchHubTab(btn.dataset.tab);
    });

    // ESC 或背景点击后清理密码输入框
    const dlg = $("modelHubDialog");
    if (dlg) {
      dlg.addEventListener("close", () => {
        subscriptionLogin?.abort();
        subscriptionMessage = "";
        if ($("developmentPanel")) $("developmentPanel").open = false;
        if ($("subscriptionPanel")) $("subscriptionPanel").open = false;
        const keyInput = $("inspAPIKey");
        if (keyInput) keyInput.value = "";
      });
    }

    refreshHub();
  }

  window.auraUpdateComposerModel = updateComposerModel;
  window.auraRefreshModelHub = refreshHub;
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initModelHubUI);
  } else {
    initModelHubUI();
  }
})();
