// 草稿按会话隔离，文件只在发送消息时上传。
let pickerConversation = null;
const attachmentPicker = document.getElementById("attachmentPicker");
const attachmentPreview = document.getElementById("attachmentPreview");
let previewURL = "";
let previewSequence = 0;

function fileSizeLabel(size) {
  if (size < 1024) return size + " B";
  if (size < 1048576) return Math.ceil(size / 1024) + " KiB";
  return (size / 1048576).toFixed(1) + " MiB";
}

function attachmentButton(label, action) {
  const button = document.createElement("button");
  button.type = "button";
  button.textContent = label;
  button.onclick = action;
  return button;
}

function renderAttachmentDraft() {
  const list = document.getElementById("attachmentDraft");
  list.replaceChildren();
  const uploading = sendingDrafts.get(activeConvId)?.files.length > 0;
  const draft = getComposerDraft(activeConvId);
  const needsReceipt = draft.missing > 0 && draft.unconfirmed && !!draft.requestId && draft.receipt !== "unseen";
  $("attachBtn").disabled = sendingDrafts.has(activeConvId) || !bootReady || needsReceipt || draft.receipt === "checking";
  $("missingFiles").hidden = !draft.missing || (needsReceipt && draft.receipt !== "failed");
  $("missingFilesText").textContent = needsReceipt
    ? "原消息可能已送达。放弃附件后将作为新消息发送。"
    : "刷新后请重新添加 " + draft.missing + " 个附件";
  $("dismissMissingFiles").textContent = needsReceipt ? "放弃原附件" : draft.files.length ? "忽略缺失附件" : "仅保留文字";
  syncSendButton();

  for (const file of draft.files) {
    const chip = document.createElement("span");
    chip.className = "attachment-chip";
    const name = document.createElement("span");
    name.textContent = file.name;
    const remove = attachmentButton("×", () => {
      const latest = getComposerDraft(activeConvId);
      saveComposerDraft(activeConvId, {...latest, files: latest.files.filter(f => f !== file), requestId: "", unconfirmed: false, receipt: "", error: ""});
      renderAttachmentDraft();
      document.getElementById("promptInput").focus();
    });
    remove.disabled = uploading || draft.receipt === "checking";
    remove.setAttribute("aria-label", "移除 " + file.name);
    chip.append(name, remove);
    list.append(chip);
  }
  if (uploading) list.append("正在发送附件…");
}

document.getElementById("dismissMissingFiles").onclick = () => {
  saveComposerDraft(activeConvId, {...getComposerDraft(activeConvId), missing: 0, requestId: "", unconfirmed: false, receipt: "", error: ""});
  renderAttachmentDraft();
  $("promptInput").focus();
};
document.getElementById("attachBtn").onclick = () => {
  pickerConversation = activeConvId;
  attachmentPicker.click();
};
attachmentPicker.oncancel = () => { pickerConversation = null; };
attachmentPicker.onchange = () => {
  const id = pickerConversation ?? activeConvId;
  pickerConversation = null;
  const draft = getComposerDraft(id);
  const added = Array.from(attachmentPicker.files);
  attachmentPicker.value = "";
  if (id !== activeConvId || sendingDrafts.has(id) || !added.length) return;
  const files = [...draft.files, ...added];
  if (files.length > 4 || files.some(f => f.size > 8 * 1048576) || files.reduce((sum,f) => sum + f.size, 0) > 16 * 1048576) {
    alert("每条消息最多附 4 个文件，单文件最多 8 MiB，合计最多 16 MiB。");
    return;
  }
  const replacingMissing = draft.missing > 0;
  saveComposerDraft(id, {
    ...draft,
    files,
    missing: Math.max(0, draft.missing - added.length),
    requestId: replacingMissing ? draft.requestId : "",
    receipt: replacingMissing ? draft.receipt : "",
    unconfirmed: replacingMissing ? draft.unconfirmed : false,
    error: replacingMissing ? draft.error : "",
  });
  renderAttachmentDraft();
};

async function getAttachmentBlob(convID, file) {
  const res = await fetch("/api/v1/conversations/" + encodeURIComponent(convID) + "/attachments/" + encodeURIComponent(file.id), {headers:{Authorization:"Bearer " + token}});
  if (!res.ok) throw Error(res.status === 401 ? "请重新连接 Runtime" : "无法读取附件，请检查连接或文件是否仍然存在");
  return res.blob();
}

attachmentPreview.addEventListener("close", () => {
  previewSequence++;
  document.getElementById("attachmentBody").replaceChildren();
  URL.revokeObjectURL(previewURL);
  previewURL = "";
});
document.getElementById("closeAttachment").onclick = () => attachmentPreview.close();

function renderAttachments(container, convID, files) {
  for (const file of files || []) {
    const row = document.createElement("div");
    row.className = "attachment-card";
    const name = document.createElement("strong");
    name.textContent = file.name;
    const size = document.createElement("small");
    size.textContent = fileSizeLabel(file.size);
    row.append(name, size);
    const image = ["image/jpeg","image/png","image/webp","image/gif"].includes(file.media_type);
    if (image || file.media_type.startsWith("text/")) {
      row.append(attachmentButton("预览", async () => {
        const sequence = ++previewSequence;
        const body = document.getElementById("attachmentBody");
        document.getElementById("attachmentTitle").textContent = file.name;
        body.textContent = "正在读取…";
        attachmentPreview.showModal();
        try {
          const blob = await getAttachmentBlob(convID, file);
          if (sequence !== previewSequence || !attachmentPreview.open) return;
          if (image) {
            const img = document.createElement("img");
            img.alt = file.name;
            previewURL = URL.createObjectURL(blob);
            img.src = previewURL;
            body.replaceChildren(img);
          } else {
            const text = await blob.slice(0, 65536).text();
            if (sequence === previewSequence) body.textContent = text + (blob.size > 65536 ? "\n…（仅预览前 64 KiB）" : "");
          }
        } catch (error) { if (sequence === previewSequence) body.textContent = error.message; }
      }));
    }
    row.append(attachmentButton("下载", async event => {
      const button = event.currentTarget;
      button.disabled = true;
      try {
        const url = URL.createObjectURL(await getAttachmentBlob(convID, file));
        const link = document.createElement("a");
        link.href = url;
        link.download = file.name;
        document.body.append(link);
        link.click();
        link.remove();
        setTimeout(() => URL.revokeObjectURL(url), 30000);
      } catch (error) { alert(error.message); }
      finally { button.disabled = false; }
    }));
    container.append(row);
  }
}
