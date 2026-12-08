// 每行分别提供会话入口和操作按钮，列表同步时保留焦点及已打开菜单的锚点。
const conversationIcons = {
  more: '<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>',
  rename: '<path d="m4 16 12-12 4 4L8 20H4zM13 7l4 4"/>',
  pin: '<path d="m9 3 9 3-2 2-1 5 2 3-11-3 3-2 2-5zM10 14l-3 7"/>',
  fork: '<circle cx="6" cy="5" r="2"/><circle cx="6" cy="19" r="2"/><circle cx="18" cy="6" r="2"/><path d="M6 7v10m0-4h4a8 8 0 0 0 8-5"/>',
  share: '<path d="M12 15V3m-4 4 4-4 4 4M5 12v8h14v-8"/>',
  delete: '<path d="M4 6h16M9 6V3h6v3M6 6l1 15h10l1-15M10 10v7m4-7v7"/>',
};
function conversationIcon(name) {
  return '<svg viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">' + conversationIcons[name] + '</svg>';
}

let conversationMenuAnchor = null;
document.addEventListener("pointerdown", e => {
  if (conversationMenuAnchor && !conversationMenuAnchor.contains(e.target) && !$("conversationMenu").contains(e.target)) closeConversationMenu();
});
window.addEventListener("resize", () => closeConversationMenu());

function renderConversationRows(list, conversations) {
  const previous = new Map(Array.from(list.children, row => [row.dataset.id, row]));
  conversations.forEach((c, i) => {
    let row = previous.get(c.id);
    previous.delete(c.id);
    if (!row) {
      row = document.createElement("div");
      row.className = "history-row";
      row.dataset.id = c.id;
      row.innerHTML = '<button class="hist"><span class="hist-name"></span><span class="hist-pin">' + conversationIcon("pin") +
        '</span><span class="dot"></span></button><button class="hist-more" aria-label="更多操作" aria-haspopup="menu" aria-expanded="false">' + conversationIcon("more") + '</button>';
      row.firstChild.onclick = () => selectConversation(c.id);
      row.lastChild.onclick = () => conversationMenuAnchor === row.lastChild ? closeConversationMenu(true) : openConversationMenu(row);
      row.oncontextmenu = e => { e.preventDefault(); openConversationMenu(row); };
      row.onkeydown = e => {
        if ((e.shiftKey && e.key === "F10") || e.key === "ContextMenu" || (e.key === "ArrowDown" && e.target === row.lastChild)) {
          e.preventDefault(); openConversationMenu(row);
        }
      };
    }
    row.conversation = c;
    const btn = row.firstChild;
    btn.querySelector(".hist-name").textContent = c.title;
    btn.title = c.title;
    btn.querySelector(".hist-pin").hidden = !c.pinned;
    btn.querySelector(".dot").classList.toggle("running", c.status === "running");
    if (c.id === activeConvId) btn.setAttribute("aria-current","page");
    else btn.removeAttribute("aria-current");
    if (list.children[i] !== row) list.insertBefore(row, list.children[i] || null);
  });
  for (const row of previous.values()) row.remove();
  if (conversationMenuAnchor && !conversationMenuAnchor.isConnected) closeConversationMenu();
}

function closeConversationMenu(focus = false) {
  const menu = $("conversationMenu");
  const anchor = conversationMenuAnchor;
  if (!anchor) return;
  conversationMenuAnchor = null;
  menu.hidePopover();
  anchor.setAttribute("aria-expanded", "false");
  if (focus && anchor.isConnected) anchor.focus();
}

function openConversationMenu(row) {
  const menu = $("conversationMenu");
  const anchor = row.lastChild;
  const c = row.conversation;
  closeConversationMenu();
  conversationMenuAnchor = anchor;
  anchor.setAttribute("aria-expanded","true");
  menu.replaceChildren();
  for (const [action, label] of [["rename","重命名"],["pin",c.pinned ? "取消置顶" : "置顶"],["fork","创建聊天分支"],["share","分享对话"],["delete","永久删除"]]) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.setAttribute("role","menuitem");
    btn.dataset.action = action;
    btn.innerHTML = conversationIcon(action);
    btn.append(document.createTextNode(label));
    btn.onclick = async () => {
      closeConversationMenu(true);
      if (action === "pin") {
        try {
          await api('/api/v1/conversations/' + encodeURIComponent(c.id), { method: 'PATCH', body: JSON.stringify({pinned: !c.pinned}) });
          await loadConversations();
          if (anchor.isConnected) anchor.focus();
        } catch (err) { alert(err.message); }
      } else openConversationAction(action,c);
    };
    menu.append(btn);
  }
  menu.showPopover();
  const rect = anchor.getBoundingClientRect();
  menu.style.left = Math.max(6, Math.min(rect.left, innerWidth - menu.offsetWidth - 6)) + "px";
  menu.style.top = (rect.bottom + menu.offsetHeight + 6 <= innerHeight ? rect.bottom + 3 : Math.max(6, rect.top - menu.offsetHeight - 3)) + "px";
  menu.firstChild.focus();
  menu.onkeydown = e => {
    const buttons = Array.from(menu.children);
    const index = buttons.indexOf(document.activeElement);
    if (e.key === "Escape") { e.preventDefault(); closeConversationMenu(true); return; }
    if (e.key === "Tab") { closeConversationMenu(true); return; }
    const targets = {ArrowDown:(index+1)%buttons.length, ArrowUp:(index+buttons.length-1)%buttons.length, Home:0, End:buttons.length-1};
    if (Object.hasOwn(targets,e.key)) { e.preventDefault(); buttons[targets[e.key]].focus(); }
  };
  menu.ontoggle = () => { if (!menu.matches(":popover-open")) closeConversationMenu(); };
}

async function openConversationBranch(sourceID, turnID, dialog, opening) {
  const selection = activeConvId;
  const files = await Promise.all((opening?.attachments || []).map(async file =>
    new File([await getAttachmentBlob(sourceID, file)], file.name, {type:file.media_type})));
  const boundary = opening ? {before_turn_id:turnID} : {through_turn_id:turnID};
  const branch = await api("/api/v1/conversations/" + encodeURIComponent(sourceID) + "/branches", {
    method: "POST", body: JSON.stringify(boundary),
  });
  if (opening) {
    conversationDrafts.set(branch.id, opening.text || "");
    if (files.length) attachmentDrafts.set(branch.id, files);
  }
  dialog?.close();
  if (activeConvId !== selection) {
    await loadConversations();
    return;
  }
  await selectConversation(branch.id);
  if (activeConvId === branch.id) {
    switchTab("chat");
    $("promptInput").focus();
  }
}

async function openConversationAction(action, c) {
  const dialog = $("conversationAction");
  const path = '/api/v1/conversations/' + encodeURIComponent(c.id);
  const form = document.createElement("form");
  form.innerHTML = '<h2 id="conversationActionTitle"></h2><p class="history-subtitle"></p><div class="history-field"></div>' +
    '<p class="history-feedback" role="status"></p><div class="history-actions"><button type="button" class="btn">关闭</button></div>';
  dialog.replaceChildren(form);
  const heading = form.querySelector("h2"), subtitle = form.querySelector(".history-subtitle");
  const field = form.querySelector(".history-field"), actions = form.querySelector(".history-actions");
  const status = form.querySelector('[role="status"]');
  const close = actions.firstChild;
  close.onclick = () => dialog.close();
  heading.textContent = {rename:"重命名会话",fork:"创建聊天分支",share:"分享对话",delete:"永久删除会话"}[action];
  subtitle.textContent = c.title;
  dialog.showModal();
  dialog.oncancel = e => { if (form.getAttribute("aria-busy") === "true") e.preventDefault(); };
  let submit;
  function button(label, callback, primary = false) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "btn" + (primary ? " primary" : "");
    b.textContent = label;
    actions.append(b);
    b.onclick = async () => {
      if (b.disabled) return;
      const buttons = Array.from(form.querySelectorAll("button"));
      form.setAttribute("aria-busy","true");
      buttons.forEach(btn => btn.disabled = true);
      status.textContent = "";
      try { await callback(); } catch (err) {
        if (err.name !== "AbortError") status.textContent = err.message;
      } finally { form.removeAttribute("aria-busy"); buttons.forEach(btn => btn.disabled = false); }
    };
    if (primary) submit = b;
    return b;
  }
  form.onsubmit = e => { e.preventDefault(); submit?.click(); };
  try {
    if (action === "rename") {
      const input = document.createElement("input");
      input.setAttribute("aria-label","会话名称");
      input.maxLength = 200;
      input.value = c.title;
      field.append(input);
      input.select();
      input.focus();
      button("保存",async () => {
        await api(path,{method:"PATCH",body:JSON.stringify({title:input.value.trim()})});
        await loadConversations();
        dialog.close();
      },true);
    } else if (action === "delete") {
      field.textContent = "这会永久删除 Aura 中的这条会话和运行记录，正在执行的任务也会停止。";
      const remove = button("永久删除",async () => {
        await api(path,{method:"DELETE"});
        const rows = await loadConversations();
        if (activeConvId === c.id) await selectConversation(rows[0]?.id || "");
        dialog.close();
        if (!$("rail").hidden) ($("history").querySelector(".hist") || $("new")).focus();
      },true);
      remove.classList.add("history-danger");
    } else {
      status.textContent = "正在读取会话…";
      const snap = await api(path);
      if (!form.isConnected || !dialog.open) return;
      status.textContent = "";
      if (action === "fork") {
        const select = document.createElement("select");
        const label = document.createElement("label");
        label.textContent = "复制到哪一轮";
        const titles = new Map();
        for (const item of snap.items || []) {
          if (item.message?.role === "user" && !titles.has(item.turn_id)) titles.set(item.turn_id,item.message.text);
        }
        for (const [i,t] of (snap.turns || []).entries()) {
          if (t.status === "running") continue;
          const title = titles.get(t.turn_id)?.split('\n')[0] || t.turn_id;
          select.add(new Option(`第 ${i+1} 轮 · ${title.slice(0,70)}`,t.turn_id));
        }
        if (!snap.turns?.length && snap.status === "idle") select.add(new Option("当前记录",""));
        if (!select.length) { field.textContent = "本轮结束后即可创建分支。"; return; }
        select.selectedIndex = select.length-1;
        label.append(select);
        field.append(label);
        button("创建分支", () => openConversationBranch(c.id, select.value, dialog), true);
      } else {
        const messages = (snap.items || []).filter(i => i.kind === "message" && i.message?.text);
        if (!messages.length) { field.textContent = "还没有可分享的对话正文。"; return; }
        const preview = document.createElement("textarea");
        preview.setAttribute("aria-label","分享正文");
        preview.value = "# " + c.title + "\n\n" + messages.map(i => "## " + (i.message.role === "user" ? "用户" : "助手") + "\n\n" + i.message.text).join("\n\n");
        field.append(preview);
        button("复制正文",async () => { await navigator.clipboard.writeText(preview.value); status.textContent = "已复制正文"; });
        button("下载 Markdown",() => {
          const href = URL.createObjectURL(new Blob([preview.value],{type:"text/markdown;charset=utf-8"}));
          const link = document.createElement("a");
          link.download = (c.title.replace(/[^\p{L}\p{N} _.-]/gu,"_").slice(0,70) || "Aura") + ".md";
          link.href=href; document.body.append(link); link.click(); link.remove();
          setTimeout(() => URL.revokeObjectURL(href),30000);
        });
        if (navigator.share) button("系统分享",() => navigator.share({title:c.title,text:preview.value}),true);
      }
    }
  } catch (err) { status.textContent = err.message; }
}
