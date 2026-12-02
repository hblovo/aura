(function (global) {
  "use strict";

  function escapeHTML(str) {
    return String(str)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function sanitizeURL(raw) {
    const trimmed = String(raw || "").trim();
    if (!trimmed) return "";
    if (/^(https?:|mailto:)/i.test(trimmed)) return trimmed;
    return "";
  }

  // 解析行内 Markdown：先保护行内代码与链接，避免误伤下划线/星号，并兼容中文标点紧贴加粗的场景。
  function renderInline(raw) {
    if (!raw) return "";
    const tokens = [];
    const stash = (html) => {
      const id = `\u0000T${tokens.length}\u0000`;
      tokens.push(html);
      return id;
    };

    // 1. 提取行内代码（支持反引号与双反引号）
    let text = String(raw).replace(/(``+)([\s\S]*?)\1|`([^`\n]+)`/g, (_, _dbl, dblBody, sglBody) => {
      const code = dblBody !== undefined ? dblBody.trim() : sglBody;
      return stash(`<code>${escapeHTML(code)}</code>`);
    });

    // 2. 转义剩余 HTML，杜绝 XSS
    text = escapeHTML(text);

    // 3. 提取 Markdown 链接 [label](url)
    text = text.replace(/\[([^\]\n]+)\]\(([^)\s]+)(?:\s+&quot;[^&]*&quot;)?\)/g, (_, label, url) => {
      const safe = sanitizeURL(url.replace(/&amp;/g, "&"));
      if (!safe) return label;
      const renderedLabel = renderInlineEmphasis(label);
      return stash(
        `<a href="${escapeHTML(safe)}" target="_blank" rel="noopener noreferrer">${renderedLabel}</a>`
      );
    });

    // 4. 自动识别裸 URL
    text = text.replace(/(^|[\s(（【])((?:https?:\/\/)[^\s<>)）】]+)/g, (match, prefix, rawUrl) => {
      let url = rawUrl;
      let trailing = "";
      while (/[.,;:!?。，；：！？]$/.test(url)) {
        trailing = url.slice(-1) + trailing;
        url = url.slice(0, -1);
      }
      const safe = sanitizeURL(url.replace(/&amp;/g, "&"));
      if (!safe) return match;
      return (
        prefix +
        stash(`<a href="${escapeHTML(safe)}" target="_blank" rel="noopener noreferrer">${escapeHTML(safe)}</a>`) +
        trailing
      );
    });

    // 5. 强调语法（加粗、斜体、删除线）
    text = renderInlineEmphasis(text);

    // 6. 还原占位符
    return text.replace(/\u0000T(\d+)\u0000/g, (_, idx) => tokens[Number(idx)] || "");
  }

  function renderInlineEmphasis(text) {
    // 粗斜体 ***text***
    text = text.replace(/\*\*\*([^\n*](?:[\s\S]*?[^\n*])?)\*\*\*/g, "<strong><em>$1</em></strong>");
    // 加粗 **text**（允许内部紧贴中英文标点）
    text = text.replace(/\*\*([^\n](?:[\s\S]*?[^\n])?)\*\*/g, (m, inner) => {
      if (!inner.trim()) return m;
      return `<strong>${inner}</strong>`;
    });
    // 加粗 __text__（限定词边界，避免破坏 __init__）
    text = text.replace(/(^|[^\w])__([^_\n](?:[\s\S]*?[^_\n])?)__(?=$|[^\w])/g, "$1<strong>$2</strong>");
    // 删除线 ~~text~~
    text = text.replace(/~~([^\n~](?:[\s\S]*?[^\n~])?)~~/g, "<del>$1</del>");
    // 斜体 *text*（避免匹配乘号空格）
    text = text.replace(/(^|[^*])\*([^*\s\n](?:[^*\n]*?[^*\s\n])?)\*(?!\*)/g, "$1<em>$2</em>");
    // 斜体 _text_（限定词边界，避免破坏 snake_case_name）
    text = text.replace(/(^|[^\w])_([^_\s\n](?:[^_\n]*?[^_\s\n])?)_(?=$|[^\w])/g, "$1<em>$2</em>");
    return text;
  }

  function isFenceStart(line) {
    return /^\s{0,3}(`{3,}|~{3,})\s*([^\s`~]*)\s*$/.exec(line);
  }

  function isFenceEnd(line, markerChar, markerLen) {
    const trimmed = line.trim();
    if (trimmed.length < markerLen) return false;
    for (let i = 0; i < trimmed.length; i++) {
      if (trimmed[i] !== markerChar) return false;
    }
    return true;
  }

  function isHorizontalRule(line) {
    return /^\s{0,3}(?:(?:\*\s*){3,}|(?:-\s*){3,}|(?:_\s*){3,})$/.test(line);
  }

  function isHeading(line) {
    return /^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/.exec(line);
  }

  function isBlockquote(line) {
    return /^\s{0,3}>\s?(.*)$/.test(line);
  }

  function matchListItem(line) {
    const m = /^(\s*)([-*+]|\d+[.)])\s+(.*)$/.exec(line);
    if (!m) return null;
    const indent = m[1].replace(/\t/g, "  ").length;
    const ordered = /^\d/.test(m[2]);
    const start = ordered ? parseInt(m[2], 10) : 1;
    return { indent, ordered, start, content: m[3] };
  }

  function splitTableRow(line) {
    let trimmed = line.trim();
    if (trimmed.startsWith("|")) trimmed = trimmed.slice(1);
    if (trimmed.endsWith("|")) trimmed = trimmed.slice(0, -1);
    return trimmed.split(/(?<!\\)\|/).map((cell) => cell.replace(/\\\|/g, "|").trim());
  }

  function isTableSeparator(line) {
    const trimmed = line.trim();
    if (!trimmed.includes("|") && !trimmed.includes("-")) return false;
    const cells = splitTableRow(trimmed);
    if (cells.length === 0) return false;
    return cells.every((c) => /^:?-{3,}:?$/.test(c));
  }

  function parseTableAlignments(line) {
    return splitTableRow(line).map((c) => {
      const left = c.startsWith(":");
      const right = c.endsWith(":");
      if (left && right) return "center";
      if (right) return "right";
      if (left) return "left";
      return "";
    });
  }

  function isBlockBoundary(lines, i) {
    const line = lines[i];
    if (!line || !line.trim()) return true;
    if (isFenceStart(line) || isHeading(line) || isBlockquote(line) || isHorizontalRule(line)) return true;
    if (matchListItem(line)) return true;
    if (line.includes("|") && i + 1 < lines.length && isTableSeparator(lines[i + 1])) return true;
    return false;
  }

  function renderCodeBlock(lang, codeLines, closed) {
    const safeLang = (lang || "").replace(/[^a-zA-Z0-9_+#.-]/g, "").toLowerCase();
    const label = safeLang || "text";
    const code = codeLines.join("\n");
    const statusAttr = closed ? "" : ' data-streaming="true"';
    return (
      `<div class="md-code"${statusAttr}>` +
        `<div class="md-code-head">` +
          `<span class="md-code-lang">${escapeHTML(label)}</span>` +
          `<button type="button" class="md-copy-btn" aria-label="复制代码">复制</button>` +
        `</div>` +
        `<pre><code>${escapeHTML(code)}</code></pre>` +
      `</div>`
    );
  }

  function renderBlocks(source) {
    const lines = String(source || "").replace(/\r\n?/g, "\n").split("\n");
    const out = [];
    let i = 0;

    while (i < lines.length) {
      const line = lines[i];

      // 跳过空行
      if (!line.trim()) {
        i++;
        continue;
      }

      // 1. 围栏代码块（支持流式尚未闭合的场景）
      const fence = isFenceStart(line);
      if (fence) {
        const marker = fence[1];
        const lang = fence[2] || "";
        const codeLines = [];
        let closed = false;
        i++;
        while (i < lines.length) {
          if (isFenceEnd(lines[i], marker[0], marker.length)) {
            closed = true;
            i++;
            break;
          }
          codeLines.push(lines[i]);
          i++;
        }
        out.push(renderCodeBlock(lang, codeLines, closed));
        continue;
      }

      // 2. 标题 #..######
      const heading = isHeading(line);
      if (heading) {
        const level = heading[1].length;
        out.push(`<h${level}>${renderInline(heading[2])}</h${level}>`);
        i++;
        continue;
      }

      // 3. 分割线
      if (isHorizontalRule(line)) {
        out.push("<hr>");
        i++;
        continue;
      }

      // 4. 引用块（递归支持内部标题、列表、代码块等）
      if (isBlockquote(line)) {
        const quoteLines = [];
        while (i < lines.length) {
          const m = /^\s{0,3}>\s?(.*)$/.exec(lines[i]);
          if (!m) break;
          quoteLines.push(m[1]);
          i++;
        }
        out.push(`<blockquote>${renderBlocks(quoteLines.join("\n"))}</blockquote>`);
        continue;
      }

      // 5. GFM 表格
      if (line.includes("|") && i + 1 < lines.length && isTableSeparator(lines[i + 1])) {
        const headers = splitTableRow(line);
        const aligns = parseTableAlignments(lines[i + 1]);
        i += 2;
        const rows = [];
        while (i < lines.length && lines[i].trim() && lines[i].includes("|")) {
          if (isFenceStart(lines[i]) || isHeading(lines[i]) || isBlockquote(lines[i])) break;
          rows.push(splitTableRow(lines[i]));
          i++;
        }
        const ths = headers
          .map((h, idx) => {
            const align = aligns[idx] ? ` style="text-align:${aligns[idx]}"` : "";
            return `<th${align}>${renderInline(h)}</th>`;
          })
          .join("");
        const trs = rows
          .map((cells) => {
            const tds = headers
              .map((_, idx) => {
                const align = aligns[idx] ? ` style="text-align:${aligns[idx]}"` : "";
                return `<td${align}>${renderInline(cells[idx] || "")}</td>`;
              })
              .join("");
            return `<tr>${tds}</tr>`;
          })
          .join("");
        out.push(
          `<div class="md-table-wrap"><table><thead><tr>${ths}</tr></thead><tbody>${trs}</tbody></table></div>`
        );
        continue;
      }

      // 6. 有序 / 无序列表（支持缩进嵌套与任务清单）
      const firstList = matchListItem(line);
      if (firstList) {
        const parsed = parseList(lines, i, firstList.indent);
        out.push(parsed.html);
        i = parsed.nextIndex;
        continue;
      }

      // 7. 普通段落（保留单换行 <br>，贴合聊天输出习惯）
      const paraLines = [];
      while (i < lines.length && !isBlockBoundary(lines, i)) {
        paraLines.push(lines[i].replace(/ {2,}$/, ""));
        i++;
      }
      if (paraLines.length > 0) {
        out.push(`<p>${paraLines.map(renderInline).join("<br>")}</p>`);
      } else {
        i++;
      }
    }

    return out.join("");
  }

  function parseList(lines, startIndex, baseIndent) {
    const first = matchListItem(lines[startIndex]);
    const tag = first.ordered ? "ol" : "ul";
    const startAttr = first.ordered && first.start !== 1 ? ` start="${first.start}"` : "";
    const items = [];
    let i = startIndex;

    while (i < lines.length) {
      if (!lines[i].trim()) {
        // 列表项之间允许单个空行，前提是下一非空行仍是同级或更深列表
        let peek = i + 1;
        while (peek < lines.length && !lines[peek].trim()) peek++;
        const nextItem = peek < lines.length ? matchListItem(lines[peek]) : null;
        if (nextItem && nextItem.indent >= baseIndent && (nextItem.indent > baseIndent || nextItem.ordered === first.ordered)) {
          i = peek;
          continue;
        }
        break;
      }

      const item = matchListItem(lines[i]);
      if (!item || item.indent < baseIndent) break;
      if (item.indent === baseIndent && item.ordered !== first.ordered) break;

      if (item.indent > baseIndent) {
        // 嵌套子列表附着到上一项
        const nested = parseList(lines, i, item.indent);
        if (items.length > 0) {
          items[items.length - 1].nested.push(nested.html);
        }
        i = nested.nextIndex;
        continue;
      }

      const taskMatch = /^\[( |x|X)\]\s+(.*)$/.exec(item.content);
      const isTask = Boolean(taskMatch);
      const checked = isTask && taskMatch[1].toLowerCase() === "x";
      const contentLines = [isTask ? taskMatch[2] : item.content];
      const nestedBlocks = [];
      i++;

      while (i < lines.length) {
        const cur = lines[i];
        if (!cur.trim()) {
          let peek = i + 1;
          while (peek < lines.length && !lines[peek].trim()) peek++;
          if (peek < lines.length) {
            const nextSub = matchListItem(lines[peek]);
            if (nextSub && nextSub.indent > baseIndent) {
              i = peek;
              continue;
            }
          }
          break;
        }
        const sub = matchListItem(cur);
        if (sub) {
          if (sub.indent > baseIndent) {
            const nested = parseList(lines, i, sub.indent);
            nestedBlocks.push(nested.html);
            i = nested.nextIndex;
            continue;
          }
          break;
        }
        if (isFenceStart(cur) || isHeading(cur) || isBlockquote(cur) || isHorizontalRule(cur)) {
          const leadSpaces = cur.match(/^(\s*)/)[1].replace(/\t/g, "  ").length;
          if (leadSpaces <= baseIndent) break;
          // 列表项内部的缩进引用块或代码块
          const innerLines = [];
          while (i < lines.length) {
            if (!lines[i].trim()) {
              innerLines.push("");
              i++;
              continue;
            }
            const curLead = lines[i].match(/^(\s*)/)[1].replace(/\t/g, "  ").length;
            if (curLead <= baseIndent) break;
            innerLines.push(lines[i].slice(Math.min(lines[i].length, baseIndent + 2)));
            i++;
          }
          nestedBlocks.push(renderBlocks(innerLines.join("\n")));
          continue;
        }
        contentLines.push(cur.trim());
        i++;
      }

      items.push({ isTask, checked, contentLines, nested: nestedBlocks });
    }

    const htmlItems = items
      .map((it) => {
        const body = it.contentLines.map(renderInline).join("<br>");
        const nested = it.nested.join("");
        if (it.isTask) {
          const checkAttr = it.checked ? " checked" : "";
          return `<li class="md-task"><input type="checkbox" disabled${checkAttr}><span>${body}</span>${nested}</li>`;
        }
        return `<li>${body}${nested}</li>`;
      })
      .join("");

    return { html: `<${tag}${startAttr}>${htmlItems}</${tag}>`, nextIndex: i };
  }

  function renderMarkdown(source) {
    if (!source) return "";
    return renderBlocks(source);
  }

  const api = { renderMarkdown, renderInline, escapeHTML };
  if (typeof module !== "undefined" && module.exports) {
    module.exports = api;
  }
  if (global) {
    global.auraRenderMarkdown = renderMarkdown;
  }
})(typeof window !== "undefined" ? window : globalThis);
