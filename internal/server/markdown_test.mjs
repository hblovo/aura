import test from "node:test";
import assert from "node:assert/strict";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const { renderMarkdown } = require("./web/markdown.js");

test("renders headings, CJK bold/punctuation, inline code, and preserves snake_case", () => {
  const md = [
    "## 主要问题",
    "",
    "**综合评分：7.5/10。**压缩术语，不要误伤 `snake_case_name` 与 user_id_count。",
    "- **“无锁事件循环”**：建议改写",
  ].join("\n");

  const html = renderMarkdown(md);
  assert.match(html, /<h2>主要问题<\/h2>/);
  assert.match(html, /<strong>综合评分：7\.5\/10。<\/strong>压缩术语/);
  assert.match(html, /<code>snake_case_name<\/code>/);
  assert.match(html, /user_id_count/);
  assert.doesNotMatch(html, /<em>id<\/em>/);
  assert.match(html, /<ul><li><strong>“无锁事件循环”<\/strong>：建议改写<\/li><\/ul>/);
});

test("renders closed and streaming unclosed fenced code blocks with copy header", () => {
  const closed = renderMarkdown("```go\nfmt.Println(\"<hi>\")\n```");
  assert.match(closed, /<div class="md-code">/);
  assert.match(closed, /<span class="md-code-lang">go<\/span>/);
  assert.match(closed, /<button type="button" class="md-copy-btn"/);
  assert.match(closed, /&lt;hi&gt;/);

  const streaming = renderMarkdown("```ts\nconst x = 1;");
  assert.match(streaming, /data-streaming="true"/);
  assert.match(streaming, /const x = 1;/);
});

test("renders nested blockquote with lists, GFM table, and task list", () => {
  const md = [
    "> **AURA｜运行时**  ",
    "> *Go / WebSocket*",
    ">",
    "> - 支持子任务",
    "",
    "| 字段 | 说明 |",
    "| --- | ---: |",
    "| `TTFT` | 1.2s |",
    "",
    "- [x] 已完成",
    "- [ ] 待处理",
  ].join("\n");

  const html = renderMarkdown(md);
  assert.match(html, /<blockquote><p><strong>AURA｜运行时<\/strong><br><em>Go \/ WebSocket<\/em><\/p><ul><li>支持子任务<\/li><\/ul><\/blockquote>/);
  assert.match(html, /<div class="md-table-wrap"><table><thead><tr><th>字段<\/th><th style="text-align:right">说明<\/th><\/tr><\/thead><tbody><tr><td><code>TTFT<\/code><\/td><td style="text-align:right">1\.2s<\/td><\/tr><\/tbody><\/table><\/div>/);
  assert.match(html, /<li class="md-task"><input type="checkbox" disabled checked><span>已完成<\/span><\/li>/);
});

test("sanitizes XSS payloads and dangerous link protocols", () => {
  const md = [
    `<script>alert(1)</script><img src=x onerror=alert(2)>`,
    `[click](javascript:alert(3))`,
    `[safe](https://example.com/docs?a=1&b=2)`,
  ].join("\n");

  const html = renderMarkdown(md);
  assert.doesNotMatch(html, /<script>/i);
  assert.doesNotMatch(html, /<img/i);
  assert.doesNotMatch(html, /javascript:/i);
  assert.match(html, /&lt;script&gt;alert\(1\)&lt;\/script&gt;/);
  assert.match(html, /<a href="https:\/\/example\.com\/docs\?a=1&amp;b=2" target="_blank" rel="noopener noreferrer">safe<\/a>/);
});
