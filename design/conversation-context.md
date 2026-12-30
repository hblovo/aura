# 长对话上下文

## 输入预算与压缩

Aura 原生 Agent 在每次请求模型前估算系统指令、工具定义、历史消息、工具参数及结果，并为本轮图片预留空间。服务默认分配 32,768 个输入 token，可用 `aura serve --context-budget 65536` 调整。模型目录报告更小的输入上限时取较小值，容灾路由使用候选模型中最小的已知上限。文本与图片用量均为估算值。目录来源包括 [Claude Models API](https://platform.claude.com/docs/en/api/models/list) 和 [Gemini Models API](https://ai.google.dev/api/models)。

达到有效预算的 80% 后自动压缩，最近原文的保留目标为预算的 20%。同批工具调用和结果成组保留。摘要由本轮选定的模型生成，每次摘要请求关闭工具，超长历史分段处理。单条当前提问独自超出预算时，界面提示缩短输入。用户也可在会话空闲时点击输入框上方的「压缩上下文」，在聊天或运行记录中展开摘要。

摘要是带有原文结束位置的持久化记录。模型获得最近一次成功的摘要、边界之后的原文和本轮系统指令。聊天、运行记录和原附件可以继续回看。分段生成失败或被中断时，先前可用的上下文继续有效。Codex 和 Claude Code 的私有线程各自管理上下文。

## 跨引擎续聊

同一条 Aura 对话分别保存 Codex 和 Claude Code 的原生线程。切换时保留离开的线程，切回后恢复对应线程，只补入它上次确认接收之后的已完成轮次。分支和回退保留历史及当轮来源，清空所有线程绑定和接收标记。交接前失败可在下次输入时重新交接，已确认交接且终态已落盘的轮次即便回复失败也不重复补发。

交接使用有效摘要、可见对话、附件路径和工具结果，省略推理、工具参数与内部事件。按时间从近到远取舍，再按原顺序发送。转义后总预算为 32 KiB，单条最多 8 KiB，工具结果最多 1.5 KiB。切换模型来源时，这些资料可能传给新来源。

- Codex 在 `turn/start` 前调用 `thread/inject_items` 追加开发者消息。接口失败时停止本轮，保留用户原文。
- Claude Code 通过本次 SDK 会话的 `UserPromptSubmit` Hook 传递 `additionalContext`。若适配器没有读取上下文，界面提示核对结果，避免自动重发。此实现依赖本机 POSIX 命令和允许执行 Hook 的环境。
- 用户消息只带原文和原生图片。交接内容和文件交付规则仍可出现在本机诊断记录中。回复标签展示当轮引擎、所选模型和已知来源，代理有可能将模型别名映射到其他上游。

### 本机复验

1. 在独立工作区新建 Codex 会话，要求记住随机值 A。切到 Claude Code，给出新值 B 并只追问 A。
2. 重启 Aura，切回 Codex，给出 C 并追问 A 和 B。再切回 Claude Code，追问全部三个值。每次追问都不要重发之前的值。
3. 核对两个引擎各自恢复初次分配的线程 ID。通过 Codex 的 `thread/read` 和 Claude Agent SDK 的 `getSessionMessages` 比较各自的两条用户消息，检查原文、顺序及 Codex 预览。再刷新 Aura，检查每条回复仍显示当轮选择。

## 分支与回退

「从此处分支」创建新会话并包含所选轮的回复。「回退编辑」从这一轮提问之前新建会话，把提问和附件放回当前浏览器的输入框，用户编辑后再发送。两种操作都保存来源及轮次，继承引擎和模型。外部引擎下次接收消息时建立独立线程。源会话和工作区文件保留。

公共接口支持通过 `POST /api/v1/conversations/{id}/compact` 启动压缩，从 WebSocket 轮次事件获取结果。分支接口 `POST /api/v1/conversations/{id}/branches` 接受含本轮的 `through_turn_id` 或回到本轮之前的 `before_turn_id`。

## 验收

- Agent 回归覆盖自动和手动压缩、超长来源分段、已返回工具批次的保留、超长提问、失败和中断。
- Runtime 回归分别对 Codex 和 Claude Code 的协议夹具检查了从首轮和后续轮回退、保留选定前缀并新开线程。
- 浏览器回归通过真实的 `aura serve` 操作按钮，检查压缩、重启续聊、回退后输入框焦点与附件、编辑重发和源会话独立性。桌面及 390 像素视口覆盖 Chromium 和 WebKit。运行 `go test -race -count=1 ./...`，构建服务后在 `tests/browser` 使用 `AURA_TEST_BINARY=/绝对路径/aura npm test`，WebKit 增加 `AURA_BROWSER=webkit`。
- 真模型验收在临时工作区通过 Moonshot 中国站的 `kimi-k3.1-pro` 完成。模型记住随机发布代号，手动压缩的摘要包含该代号，服务重启后追问仍返回正确值。

对齐的参考版本为 OpenVaala `621c93e`。[压缩策略](https://github.com/VaalaCat/openvaala/blob/621c93e792924ff0d8ba315dcabefbc3c046c1cf/pkg/agent/agent_context/compact.go) · [回退与分支验收](https://github.com/VaalaCat/openvaala/blob/621c93e792924ff0d8ba315dcabefbc3c046c1cf/internal/tui/tui_e2e_test.go)
