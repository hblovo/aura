(() => {
  const root = $("pendingQueue");
  if (!root) return;

  let lastConvId = "";
  let expanded = false;
  let nextEditToken = 0;
  let editing = null; // { token, id, baseRevision, serverText, draftText, hasAttachments, kind, conflict }
  let confirmDeleteState = null; // { id, revision }
  let rowError = null; // { id, message }
  let panelNotice = "";
  const resyncPending = [];
  const parkedDrafts = new Map();
  const busyIDs = new Set();
  const expandedTexts = new Set();
  let lastRenderSig = "";
  let pendingFocus = null; // { type, id, prevOrder }
  let pendingDeleteFocus = null; // { convId, prevOrder, deletedId }

  function el(tag, text, className) {
    const node = document.createElement(tag);
    if (text) node.textContent = text;
    if (className) node.className = className;
    return node;
  }

  function btn(label, ariaLabel, className, onClick) {
    const node = el("button", label, "pq-btn" + (className ? " " + className : ""));
    node.type = "button";
    if (ariaLabel) node.setAttribute("aria-label", ariaLabel);
    node.onclick = onClick;
    return node;
  }

  function getCtx() {
    if (typeof window.auraGetSessionContext === "function") {
      return window.auraGetSessionContext();
    }
    return {
      convId: "",
      harness: "builtin",
      status: "idle",
      activeTurnId: "",
      activeTurnCompacting: false,
      queueSynced: false,
      pendingInputs: [],
    };
  }

  function canSteerItem(ctx, item) {
    return Boolean(
      item.kind === "next_turn" &&
      ctx.status === "running" &&
      ctx.activeTurnId &&
      (ctx.harness || "builtin") === "builtin" &&
      !ctx.activeTurnCompacting &&
      (!item.attachments || item.attachments.length === 0)
    );
  }

  function isLongText(text) {
    if (!text) return false;
    return text.length > 140 || text.split("\n").length > 3;
  }

  function computeSignature(ctx) {
    const list = ctx.pendingInputs || [];
    const presentIDs = new Set(list.map((x) => x.id));
    if (editing) presentIDs.add(editing.id);
    const activeBusy = Array.from(busyIDs).filter((id) => presentIDs.has(id)).sort();
    return JSON.stringify({
      c: ctx.convId,
      s: ctx.status,
      t: ctx.activeTurnId,
      cp: ctx.activeTurnCompacting,
      h: ctx.harness,
      sy: ctx.queueSynced,
      rp: resyncPending.length,
      drafts: Array.from(parkedDrafts.keys()),
      ex: expanded,
      pi: list,
      ed: editing ? {
        tk: editing.token,
        id: editing.id,
        rev: editing.baseRevision,
        ct: editing.conflict?.type || "",
        cl: editing.conflict?.latestRevision || 0,
        cm: editing.conflict?.message || "",
      } : null,
      cd: confirmDeleteState,
      re: rowError,
      pn: panelNotice,
      bs: activeBusy,
      et: Array.from(expandedTexts).sort(),
    });
  }

  function triggerResyncOnUnknownOutcome(convId, meta) {
    resyncPending.push(meta);
    panelNotice = "";
    if (typeof window.auraResyncSession === "function") {
      window.auraResyncSession(convId);
    }
  }

  function reconcileWithServer(ctx) {
    if (ctx.convId !== lastConvId) {
      lastConvId = ctx.convId;
      expanded = false;
      editing = null;
      confirmDeleteState = null;
      rowError = null;
      panelNotice = "";
      resyncPending.length = 0;
      parkedDrafts.clear();
      busyIDs.clear();
      expandedTexts.clear();
      pendingFocus = null;
      pendingDeleteFocus = null;
      return;
    }
    if (!ctx.queueSynced) return;

    const list = ctx.pendingInputs || [];
    const byId = new Map(list.map((item) => [item.id, item]));

    // 处理网络结果未知后的重同步核对结论。
    const notices = [];
    for (const pending of resyncPending.splice(0)) {
      const latest = byId.get(pending.id);
      if (rowError?.id === pending.id) rowError = null;
      if (pending.action === "edit") {
        if (latest && latest.revision > pending.baseRevision && latest.text === pending.expectedText) {
          finishSavedEdit(pending.id, pending.editToken);
          notices.push("已重新核对最新快照：修改已生效。");
        } else if (latest?.revision === pending.baseRevision) {
          rowError = { id: pending.id, message: "已重新核对服务端状态：修改尚未保存，可重新保存。" };
        }
      } else if (pending.action === "delete") {
        if (confirmDeleteState?.id === pending.id) confirmDeleteState = null;
        if (!latest) {
          notices.push("已重新核对最新快照：该消息已撤回或离开队列。");
        } else {
          rowError = { id: pending.id, message: "已重新核对服务端状态：撤回尚未生效，请确认后再操作。" };
        }
      } else if (!latest) {
        notices.push("已重新核对最新快照：消息已离开队列。");
      } else if (latest.kind === "current_turn") {
        notices.push("已重新核对最新快照：消息位于本轮补充队列。");
      } else if (list.find(item => item.kind === "next_turn")?.id === latest.id) {
        notices.push("已重新核对最新快照：消息位于普通队首。");
      } else {
        notices.push("已重新核对最新快照：消息仍在普通队列中，尚未到队首。");
      }
    }
    if (notices.length) panelNotice = notices.join(" ");

    if (pendingDeleteFocus && pendingDeleteFocus.convId === ctx.convId && !byId.has(pendingDeleteFocus.deletedId)) {
      pendingFocus = {
        type: "adjacent",
        prevOrder: pendingDeleteFocus.prevOrder,
        deletedId: pendingDeleteFocus.deletedId,
      };
      pendingDeleteFocus = null;
    }

    // 撤回确认绑定开始确认时的版本号；若他端已更新该条目，立即取消旧确认并提示核对新版。
    if (confirmDeleteState) {
      const latest = byId.get(confirmDeleteState.id);
      if (!latest) {
        confirmDeleteState = null;
      } else if (latest.revision !== confirmDeleteState.revision) {
        confirmDeleteState = null;
        rowError = { id: latest.id, message: "该消息刚被更新，已取消原撤回确认，请核对最新内容后再操作。" };
      }
    }

    if (rowError && rowError.id && !byId.has(rowError.id) && editing?.id !== rowError.id) {
      rowError = null;
    }

    if (editing) {
      const latest = byId.get(editing.id);
      if (!latest) {
        if (editing.conflict?.type !== "departed") {
          editing.conflict = {
            type: "departed",
            latestRevision: 0,
            latestText: "",
            message: "该消息已离开待处理队列，本地修改已保留供复制。",
          };
          expanded = true;
        }
      } else if (latest.revision !== editing.baseRevision) {
        editing.serverText = latest.text;
        editing.kind = latest.kind;
        editing.hasAttachments = Boolean(latest.attachments && latest.attachments.length > 0);
        editing.conflict = {
          type: "updated",
          latestRevision: latest.revision,
          latestText: latest.text,
          message: "另一端已更新这条消息，请选择载入新版或基于新版重新保存。",
        };
      } else {
        editing.serverText = latest.text;
        editing.kind = latest.kind;
        editing.hasAttachments = Boolean(latest.attachments && latest.attachments.length > 0);
      }
    }

    if (list.length === 0 && !editing && !parkedDrafts.size) {
      expanded = false;
    }
  }

  async function mutatePending(convId, path, method, revision, bodyObj) {
    const reqHeaders = {
      ...headers(),
      "If-Match": `"${revision}"`,
    };
    const opts = { method, headers: reqHeaders };
    if (bodyObj !== undefined) {
      opts.body = JSON.stringify(bodyObj);
    }
    const res = await fetch(`/api/v1/conversations/${encodeURIComponent(convId)}/pending-inputs/${path}`, opts);
    if (res.status === 401) {
      authOverlay.style.display = "flex";
      return { status: 401, error: "unauthorized" };
    }
    if (res.status === 204) {
      return { status: 204, error: "" };
    }
    let error = `HTTP ${res.status}`;
    try {
      const data = await res.json();
      if (data?.error) error = data.error;
    } catch {}
    return { status: res.status, error };
  }

  function startEdit(item) {
    confirmDeleteState = null;
    rowError = null;
    panelNotice = "";
    if (editing && (editing.draftText !== editing.serverText || busyIDs.has(editing.id))) {
      parkedDrafts.set(editing.id, editing);
    }
    editing = parkedDrafts.get(item.id) || {
      token: ++nextEditToken,
      id: item.id,
      baseRevision: item.revision,
      serverText: item.text || "",
      draftText: item.text || "",
      hasAttachments: Boolean(item.attachments && item.attachments.length > 0),
      kind: item.kind,
      conflict: null,
    };
    parkedDrafts.delete(item.id);
    expanded = true;
    pendingFocus = { type: "edit-input", id: item.id };
    render(true);
  }

  function finishSavedEdit(id, token) {
    if (parkedDrafts.get(id)?.token === token) parkedDrafts.delete(id);
    if (editing?.token !== token) return;
    editing = null;
    pendingFocus = { type: "row-edit", id };
  }

  function cancelEdit() {
    if (!editing) return;
    const id = editing.id;
    const departed = editing.conflict?.type === "departed";
    editing = null;
    rowError = null;
    const ctx = getCtx();
    if (departed || !(ctx.pendingInputs || []).some((x) => x.id === id)) {
      if ((ctx.pendingInputs || []).length === 0) {
        expanded = false;
        pendingFocus = { type: "composer" };
      } else {
        pendingFocus = { type: "toggle" };
      }
    } else {
      pendingFocus = { type: "row-edit", id };
    }
    render(true);
  }

  async function saveEdit(overrideRevision) {
    if (!editing) return;
    const ctx = getCtx();
    if (!ctx.convId || !ctx.queueSynced || busyIDs.has(editing.id)) return;
    const trimmed = editing.draftText.trim();
    if (!trimmed && !editing.hasAttachments) {
      rowError = { id: editing.id, message: "消息内容不能为空" };
      render(true);
      return;
    }

    const editToken = editing.token;
    const targetId = editing.id;
    const convId = ctx.convId;
    const rev = overrideRevision || editing.baseRevision;
    const submittedText = editing.draftText;
    const expectedText = trimmed || (editing.hasAttachments ? "请查看附件" : "");
    busyIDs.add(targetId);
    rowError = null;
    panelNotice = "";
    render(true);

    try {
      const result = await mutatePending(convId, encodeURIComponent(targetId), "PATCH", rev, { text: submittedText });
      if (getCtx().convId !== convId) return;
      const stillSameEdit = Boolean(editing && editing.token === editToken && editing.id === targetId);
      if (result.status === 204) {
        // 仅当本次编辑仍处于活动状态时才关闭编辑区与恢复焦点，避免延迟响应误关其他条目的编辑框。
        finishSavedEdit(targetId, editToken);
        return;
      }
      if (!stillSameEdit) {
        rowError = { id: targetId, message: result.error || "保存失败" };
        return;
      }
      if (result.status === 412) {
        const latest = (getCtx().pendingInputs || []).find((x) => x.id === targetId);
        editing.conflict = latest
          ? {
              type: "updated",
              latestRevision: latest.revision,
              latestText: latest.text,
              message: "另一端已更新这条消息，请选择载入新版或基于新版重新保存。",
            }
          : {
              type: "updated",
              latestRevision: rev,
              latestText: editing.serverText,
              message: result.error || "该消息版本已变更，请等待队列同步后重试。",
            };
        return;
      }
      if (result.status === 409) {
        editing.conflict = {
          type: "departed",
          latestRevision: 0,
          latestText: "",
          message: result.error || "该消息已离开待处理队列，本地修改已保留供复制。",
        };
        return;
      }
      rowError = { id: targetId, message: result.error || "保存失败" };
    } catch {
      if (getCtx().convId !== convId) return;
      triggerResyncOnUnknownOutcome(convId, {
        id: targetId, action: "edit", editToken, baseRevision: rev, expectedText,
      });
    } finally {
      busyIDs.delete(targetId);
      render(false);
    }
  }

  async function confirmDelete(item, expectedRevision) {
    const ctx = getCtx();
    if (!ctx.convId || !ctx.queueSynced || busyIDs.has(item.id)) return;
    const convId = ctx.convId;
    const prevOrder = (ctx.pendingInputs || []).map((x) => x.id);
    pendingDeleteFocus = { convId, prevOrder, deletedId: item.id };
    busyIDs.add(item.id);
    rowError = null;
    panelNotice = "";
    render(true);

    try {
      const result = await mutatePending(convId, encodeURIComponent(item.id), "DELETE", expectedRevision);
      if (getCtx().convId !== convId) return;
      if (result.status === 204) {
        if (confirmDeleteState?.id === item.id) confirmDeleteState = null;
        if (editing?.id === item.id) editing = null;
        if (pendingDeleteFocus?.deletedId === item.id && !(getCtx().pendingInputs || []).some((x) => x.id === item.id)) {
          pendingFocus = { type: "adjacent", prevOrder, deletedId: item.id };
          pendingDeleteFocus = null;
        }
        return;
      }
      if (pendingDeleteFocus?.deletedId === item.id) pendingDeleteFocus = null;
      if (confirmDeleteState?.id === item.id) confirmDeleteState = null;
      rowError = { id: item.id, message: result.error || "撤回失败" };
    } catch {
      if (pendingDeleteFocus?.deletedId === item.id) pendingDeleteFocus = null;
      if (getCtx().convId !== convId) return;
      rowError = { id: item.id, message: "网络异常，正在重新核对服务端最新队列状态…" };
      triggerResyncOnUnknownOutcome(convId, { id: item.id, action: "delete", baseRevision: expectedRevision });
    } finally {
      busyIDs.delete(item.id);
      render(false);
    }
  }

  async function moveToFront(item) {
    const ctx = getCtx();
    if (!ctx.convId || !ctx.queueSynced || busyIDs.has(item.id)) return;
    const convId = ctx.convId;
    busyIDs.add(item.id);
    rowError = null;
    panelNotice = "";
    render(true);
    try {
      const result = await mutatePending(convId, encodeURIComponent(item.id) + "/move-to-front", "POST", item.revision);
      if (getCtx().convId !== convId) return;
      if (result.status !== 204) {
        rowError = { id: item.id, message: result.error || "置顶失败" };
      }
    } catch {
      if (getCtx().convId !== convId) return;
      rowError = { id: item.id, message: "网络异常，正在重新核对服务端最新队列状态…" };
      triggerResyncOnUnknownOutcome(convId, { id: item.id, action: "move" });
    } finally {
      busyIDs.delete(item.id);
      render(false);
    }
  }

  async function steerItem(item) {
    const ctx = getCtx();
    if (!ctx.convId || !ctx.queueSynced || busyIDs.has(item.id)) return;
    const convId = ctx.convId;
    const turnID = ctx.activeTurnId || "";
    busyIDs.add(item.id);
    rowError = null;
    panelNotice = "";
    render(true);
    try {
      const result = await mutatePending(convId, encodeURIComponent(item.id) + "/steer", "POST", item.revision, { turn_id: turnID });
      if (getCtx().convId !== convId) return;
      if (result.status !== 204) {
        rowError = { id: item.id, message: result.error || "加入本轮失败" };
      }
    } catch {
      if (getCtx().convId !== convId) return;
      rowError = { id: item.id, message: "网络异常，正在重新核对服务端最新队列状态…" };
      triggerResyncOnUnknownOutcome(convId, { id: item.id, action: "steer" });
    } finally {
      busyIDs.delete(item.id);
      render(false);
    }
  }

  function renderDepartedEditor(draft) {
    const card = el("div", "", "pq-item");
    card.dataset.pendingId = draft.id;
    const conflict = el("div", "", "pq-conflict");
    conflict.append(el("p", "该消息已离开待处理队列，本地修改已保留供复制。", "pq-conflict-title"));

    const box = el("div", "", "pq-conflict-box");
    box.append(el("small", "你的未保存修改（可复制，不会自动发送）"));
    box.append(el("pre", draft.draftText));
    conflict.append(box);

    const bar = el("div", "", "pq-edit-bar");
    const copyBtn = btn("复制修改文本", "复制未保存的修改文本", "is-accent", async () => {
      try {
        await navigator.clipboard.writeText(draft.draftText);
        copyBtn.textContent = "已复制 ✓";
      } catch {
        copyBtn.textContent = "复制失败";
      }
    });
    const closeBtn = btn("关闭", "关闭离线编辑区", "", () => {
      if (editing === draft) return cancelEdit();
      parkedDrafts.delete(draft.id);
      pendingFocus = { type: editing ? "edit-input" : "toggle", id: editing?.id };
      if (!editing && !parkedDrafts.size && !getCtx().pendingInputs.length) pendingFocus = { type: "composer" };
      render(true);
    });
    bar.append(copyBtn, closeBtn);
    conflict.append(bar);
    card.append(conflict);
    return card;
  }

  function renderItemRow(item, ctx, groupIdx) {
    const card = el("div", "", "pq-item");
    card.dataset.pendingId = item.id;
    const busy = busyIDs.has(item.id);
    const disabled = busy || !ctx.queueSynced;
    const isEditing = editing && editing.id === item.id;
    const isConfirming = confirmDeleteState && confirmDeleteState.id === item.id;

    if (isEditing) {
      const textarea = el("textarea", "", "pq-edit-input");
      textarea.value = editing.draftText;
      textarea.setAttribute("aria-label", "编辑待处理消息");
      if (matchMedia("(pointer: coarse)").matches) {
        textarea.setAttribute("enterkeyhint", "enter");
      }
      textarea.readOnly = disabled;
      textarea.oninput = () => {
        if (editing && editing.id === item.id) {
          editing.draftText = textarea.value;
          if (rowError?.id === item.id) {
            rowError = null;
            const errEl = card.querySelector(".pq-error");
            if (errEl) errEl.remove();
          }
        }
      };
      textarea.addEventListener("keydown", (e) => {
        if (e.isComposing || e.keyCode === 229) return;
        if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          cancelEdit();
          return;
        }
        if (e.key !== "Enter") return;
        if (matchMedia("(pointer: coarse)").matches) return;
        if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return;
        e.preventDefault();
        if (!editing?.conflict) saveEdit();
      });
      card.append(textarea);

      if (item.attachments && item.attachments.length > 0) {
        const filesEl = el("div", "", "pq-files");
        for (const a of item.attachments) {
          filesEl.append(el("span", a.name, "pq-file-chip"));
        }
        card.append(filesEl);
      }

      if (editing.conflict?.type === "updated") {
        const conflict = el("div", "", "pq-conflict");
        conflict.append(el("p", editing.conflict.message, "pq-conflict-title"));
        const compare = el("div", "", "pq-conflict-compare");
        const latestBox = el("div", "", "pq-conflict-box");
        latestBox.append(el("small", "最新正文"), el("pre", editing.conflict.latestText));
        const localBox = el("div", "", "pq-conflict-box");
        localBox.append(el("small", "本地修改"), el("pre", editing.draftText));
        compare.append(latestBox, localBox);
        conflict.append(compare);

        const bar = el("div", "", "pq-edit-bar");
        const loadLatest = btn("载入新版", "载入最新正文", "", () => {
          editing.baseRevision = editing.conflict.latestRevision;
          editing.serverText = editing.conflict.latestText;
          editing.draftText = editing.conflict.latestText;
          editing.conflict = null;
          pendingFocus = { type: "edit-input", id: item.id };
          render(true);
        });
        loadLatest.disabled = disabled;
        const saveOnLatest = btn("基于新版重新保存", "基于新版重新保存", "is-primary", () => {
          saveEdit(editing.conflict.latestRevision);
        });
        saveOnLatest.disabled = disabled;
        const cancelBtn = btn("取消", "取消编辑", "", cancelEdit);
        cancelBtn.disabled = busy;
        bar.append(loadLatest, saveOnLatest, cancelBtn);
        conflict.append(bar);
        card.append(conflict);
      } else {
        const bar = el("div", "", "pq-edit-bar");
        const saveBtn = btn(busy ? "保存中…" : "保存", "保存修改", "is-primary", () => saveEdit());
        saveBtn.disabled = disabled;
        const cancelBtn = btn("取消", "取消编辑", "", cancelEdit);
        cancelBtn.disabled = busy;
        bar.append(saveBtn, cancelBtn);
        card.append(bar);
      }

      if (rowError?.id === item.id) {
        card.append(el("p", rowError.message, "pq-error"));
      }
      return card;
    }

    const top = el("div", "", "pq-row-top");
    const copy = el("div", "", "pq-copy");
    const textExpanded = expandedTexts.has(item.id);
    const longText = isLongText(item.text);
    const p = el("p", item.text || "", "pq-text" + (longText && !textExpanded ? " is-clamped" : ""));
    copy.append(p);
    if (longText) {
      const toggleText = el("button", textExpanded ? "收起" : "展开", "pq-expand");
      toggleText.type = "button";
      toggleText.dataset.pqAction = "expand";
      toggleText.onclick = () => {
        if (expandedTexts.has(item.id)) expandedTexts.delete(item.id);
        else expandedTexts.add(item.id);
        render(true);
      };
      copy.append(toggleText);
    }
    if (item.attachments && item.attachments.length > 0) {
      const filesEl = el("div", "", "pq-files");
      for (const a of item.attachments) {
        filesEl.append(el("span", a.name, "pq-file-chip"));
      }
      copy.append(filesEl);
    }
    top.append(copy);

    if (!isConfirming) {
      const actions = el("div", "", "pq-actions");
      if (item.kind === "next_turn" && groupIdx > 0) {
        const frontBtn = btn("移到队首", "将此消息移到队首", "", () => moveToFront(item));
        frontBtn.dataset.pqAction = "move-to-front";
        frontBtn.disabled = disabled;
        actions.append(frontBtn);
      }
      if (canSteerItem(ctx, item)) {
        const steerBtn = btn("加入本轮", "将此消息加入当前轮", "is-accent", () => steerItem(item));
        steerBtn.dataset.pqAction = "steer";
        steerBtn.disabled = disabled;
        actions.append(steerBtn);
      }
      const restoreDraft = parkedDrafts.has(item.id);
      const editBtn = btn(restoreDraft ? "恢复草稿" : "编辑", restoreDraft ? "恢复未保存的修改" : "编辑此待处理消息", "", () => startEdit(item));
      editBtn.dataset.pqAction = "edit";
      editBtn.disabled = disabled;
      const delBtn = btn("撤回", "撤回此待处理消息", "is-danger", () => {
        rowError = null;
        panelNotice = "";
        confirmDeleteState = { id: item.id, revision: item.revision };
        pendingFocus = { type: "confirm-delete", id: item.id };
        render(true);
      });
      delBtn.dataset.pqAction = "delete";
      delBtn.disabled = disabled;
      actions.append(editBtn, delBtn);
      top.append(actions);
    }
    card.append(top);

    if (isConfirming) {
      const capturedRevision = confirmDeleteState.revision;
      const bar = el("div", "", "pq-confirm-bar");
      const note = item.attachments?.length
        ? "确认撤回这条消息及本次上传的附件？"
        : "确认撤回这条待处理消息？";
      bar.append(el("span", note, "pq-confirm-note"));
      const confirmBtn = btn(busy ? "撤回中…" : "确认撤回", "确认撤回此待处理消息", "is-danger", () => confirmDelete(item, capturedRevision));
      confirmBtn.dataset.pqAction = "confirm-delete";
      confirmBtn.disabled = disabled;
      const cancelBtn = btn("取消", "取消撤回", "", () => {
        confirmDeleteState = null;
        pendingFocus = { type: "row-delete", id: item.id };
        render(true);
      });
      cancelBtn.dataset.pqAction = "cancel-delete";
      cancelBtn.disabled = busy;
      bar.append(confirmBtn, cancelBtn);
      card.append(bar);
    }

    if (rowError?.id === item.id) {
      card.append(el("p", rowError.message, "pq-error"));
    }
    return card;
  }

  function captureActiveFocus() {
    const active = document.activeElement;
    if (!active || !root.contains(active)) return null;
    if (active.id === "pendingQueueToggle") return { kind: "toggle" };
    const row = active.closest("[data-pending-id]");
    const id = row?.dataset?.pendingId;
    if (!id) return null;
    if (active.classList.contains("pq-edit-input")) {
      return { kind: "edit-input", id, start: active.selectionStart, end: active.selectionEnd };
    }
    const action = active.dataset.pqAction;
    if (action) return { kind: "action", id, action };
    return null;
  }

  function restoreCapturedFocus(saved) {
    if (!saved) return;
    if (saved.kind === "toggle") {
      $("pendingQueueToggle")?.focus({ preventScroll: true });
      return;
    }
    if (saved.kind === "edit-input") {
      const ta = root.querySelector(`[data-pending-id="${CSS.escape(saved.id)}"] .pq-edit-input`);
      if (ta) {
        ta.focus({ preventScroll: true });
        try {
          ta.setSelectionRange(saved.start, saved.end);
        } catch {}
      }
      return;
    }
    if (saved.kind === "action") {
      const target = root.querySelector(
        `[data-pending-id="${CSS.escape(saved.id)}"] [data-pq-action="${CSS.escape(saved.action)}"]`,
      ) || root.querySelector(`[data-pending-id="${CSS.escape(saved.id)}"] [data-pq-action="edit"]`);
      target?.focus({ preventScroll: true });
    }
  }

  function applyPendingFocus(ctx) {
    if (!pendingFocus) return;
    const req = pendingFocus;
    pendingFocus = null;
    if (req.type === "edit-input") {
      const ta = root.querySelector(`[data-pending-id="${CSS.escape(req.id)}"] .pq-edit-input`);
      if (ta) {
        ta.focus();
        ta.setSelectionRange(ta.value.length, ta.value.length);
      }
      return;
    }
    if (req.type === "confirm-delete") {
      root.querySelector(`[data-pending-id="${CSS.escape(req.id)}"] [data-pq-action="confirm-delete"]`)?.focus();
      return;
    }
    if (req.type === "row-edit") {
      root.querySelector(`[data-pending-id="${CSS.escape(req.id)}"] [data-pq-action="edit"]`)?.focus();
      return;
    }
    if (req.type === "row-delete") {
      root.querySelector(`[data-pending-id="${CSS.escape(req.id)}"] [data-pq-action="delete"]`)?.focus();
      return;
    }
    if (req.type === "toggle") {
      $("pendingQueueToggle")?.focus();
      return;
    }
    if (req.type === "composer") {
      $("promptInput")?.focus();
      return;
    }
    if (req.type === "adjacent") {
      const curList = ctx.pendingInputs || [];
      if (curList.length === 0) {
        $("promptInput")?.focus();
        return;
      }
      const oldIdx = req.prevOrder.indexOf(req.deletedId);
      const nextId = req.prevOrder[oldIdx + 1] || req.prevOrder[oldIdx - 1] || curList[0].id;
      const target = curList.find((x) => x.id === nextId) || curList[0];
      root.querySelector(`[data-pending-id="${CSS.escape(target.id)}"] [data-pq-action="edit"]`)?.focus();
    }
  }

  function render(force = false) {
    const ctx = getCtx();
    reconcileWithServer(ctx);
    const sig = computeSignature(ctx);
    if (!force && sig === lastRenderSig) {
      if (pendingFocus) applyPendingFocus(ctx);
      return;
    }
    lastRenderSig = sig;

    const list = ctx.pendingInputs || [];
    const showPanel = list.length > 0 || Boolean(editing) || parkedDrafts.size > 0;
    if (!showPanel && panelNotice) {
      root.hidden = false;
      const notice = el("div", panelNotice, "pq-sync-note");
      notice.setAttribute("role", "status");
      notice.append(btn("关闭", "关闭队列提示", "", () => {
        panelNotice = "";
        pendingFocus = { type: "composer" };
        render(true);
      }));
      root.replaceChildren(notice);
      applyPendingFocus(ctx);
      return;
    }
    root.hidden = !showPanel;
    if (!showPanel) {
      root.replaceChildren();
      applyPendingFocus(ctx);
      return;
    }

    const savedFocus = captureActiveFocus();

    const steers = list.filter((x) => x.kind === "current_turn");
    const queued = list.filter((x) => x.kind !== "current_turn");

    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.id = "pendingQueueToggle";
    toggle.className = "pq-header";
    toggle.setAttribute("aria-expanded", String(expanded));
    toggle.setAttribute("aria-controls", "pendingQueueBody");
    const countLabel = list.length > 0 ? `待处理 ${list.length}` : "待处理 0（未保存编辑）";
    toggle.append(el("span", countLabel, "pq-count"));
    const parts = [];
    if (steers.length) parts.push(`补充本轮 ${steers.length}`);
    if (queued.length) parts.push(`接下来 ${queued.length}`);
    if (parts.length) toggle.append(el("span", parts.join(" · "), "pq-summary"));
    toggle.append(el("span", "▸", "pq-chevron"));
    toggle.onclick = () => {
      expanded = !expanded;
      render(true);
    };

    const body = el("div", "", "pq-body");
    body.id = "pendingQueueBody";
    body.hidden = !expanded;

    if (!ctx.queueSynced) {
      const syncMsg = resyncPending.length
        ? "网络结果未知，正在重新核对服务端队列状态…"
        : "连接中断，正在重新同步队列状态…";
      body.append(el("div", syncMsg, "pq-sync-note"));
    } else if (panelNotice) {
      body.append(el("div", panelNotice, "pq-sync-note"));
    }

    if (editing && editing.conflict?.type === "departed") {
      body.append(renderDepartedEditor(editing));
    }
    const presentIDs = new Set(list.map(item => item.id));
    for (const draft of parkedDrafts.values()) {
      if (!presentIDs.has(draft.id)) body.append(renderDepartedEditor(draft));
    }

    if (steers.length > 0) {
      const group = el("div", "", "pq-group");
      group.append(el("div", "补充本轮", "pq-group-title"));
      steers.forEach((item, idx) => group.append(renderItemRow(item, ctx, idx)));
      body.append(group);
    }

    if (queued.length > 0) {
      const group = el("div", "", "pq-group");
      group.append(el("div", "接下来执行", "pq-group-title"));
      queued.forEach((item, idx) => group.append(renderItemRow(item, ctx, idx)));
      body.append(group);
    }

    root.replaceChildren(toggle, body);

    if (pendingFocus) {
      applyPendingFocus(ctx);
    } else {
      restoreCapturedFocus(savedFocus);
    }
  }

  root.addEventListener("keydown", (e) => {
    if (e.key !== "Escape" || e.isComposing || e.keyCode === 229) return;
    if (confirmDeleteState) {
      e.preventDefault();
      e.stopPropagation();
      const id = confirmDeleteState.id;
      confirmDeleteState = null;
      pendingFocus = { type: "row-delete", id };
      render(true);
      return;
    }
    if (editing) {
      e.preventDefault();
      e.stopPropagation();
      cancelEdit();
      return;
    }
    if (expanded) {
      e.preventDefault();
      e.stopPropagation();
      expanded = false;
      pendingFocus = { type: "toggle" };
      render(true);
    }
  });

  if (window.visualViewport) {
    window.visualViewport.addEventListener("resize", () => {
      if (root.contains(document.activeElement)) {
        document.activeElement.closest(".pq-item")?.scrollIntoView({ block: "nearest" });
      }
    });
  }

  window.addEventListener("aura:session-state", () => render(false));
  render(true);
})();
