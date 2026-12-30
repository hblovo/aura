<div align="center">

<img src="assets/logo.svg" width="96" height="96" alt="Aura Logo" />

# AURA

**One Agent. Any Device. Anywhere.**

*Agent Unified Runtime Anywhere* — A unified, self-hosted AI agent runtime that connects your models, tools, and devices.

</div>

---

## Overview

Run Aura in a workspace to share live conversations, streaming replies, tool approvals and input queues across desktop and mobile browsers. Conversation logs are stored locally in `.aura/conversations`. Unsent text drafts stay in the browser tab.

The native agent supports layered instructions, skills, shared memory, hooks and MCP tools over stdio, HTTP or SSE. See the [extension guide](design/native-extensions.md).

For local development, [`aura develop`](docs/develop.md) lets Codex edit a Git checkout, runs your tests, and asks Claude Code to review each passing patch independently.

[Connect Codex to Aura](docs/codex-app-server.md) to continue the same conversations from a local Codex client.

## Quick start

From the repository root with Go 1.27.4 or later, run

```sh
go run ./cmd/aura serve
```

Open the **Open PWA** link printed in the terminal. Keep the link private because it contains the workspace access token. On a fresh setup, send a message to try the built-in demo without an API key.

For a live model, set `AURA_API_KEY` before starting Aura. Use `AURA_BASE_URL` and `AURA_MODEL` to select an OpenAI-compatible endpoint and model.

The [Aura + Magpie bundle](docs/magpie.md) includes a local model gateway. On the host computer, choose **使用 Magpie** and pick a model. If the list is empty, sign in with an existing subscription.

## 项目与使用说明

Aura 是一个可自托管的 AI 助手工作区。电脑和手机连接同一服务后，可以接续对话、查看工具调用、处理审批或从历史轮次创建聊天分支。

按上方 Quick start 启动，打开终端打印的 **Open PWA** 链接。初次使用可直接发送“检查当前工作区”，在「运行记录」中查看工具和回复。手机上点输入框旁的模型按钮可搜索模型，点顶栏可打开完整模型星系。

| 项目 | 说明 |
| --- | --- |
| 在线部署地址 | **待部署**。目前尚无对外开放的演示地址。上线前按[公网验收条件](docs/project-review.md#公网验收条件)验证并单独交付访问凭据。 |
| 功能与测试 | [试用步骤、界面截图、技术选型和数据操作](docs/project-review.md) · [自动化测试与发布记录](https://github.com/hblovo/aura/actions/workflows/aura.yaml) |
| 开发工时 | [按日期整理的开发记录](workhours.md)覆盖 13 个提交日期，实际总工时**待核实**。 |
| 关联仓库 | 前端、后端、测试和部署配置均在本仓库。[OpenVaala](https://github.com/VaalaCat/openvaala) 是扩展机制与移动端交互的参考项目。 |

### AI 使用说明

开发中使用 OpenAI Codex 辅助对照需求、编写和审查代码、生成回归用例、排查 CI 失败及整理文档。例如，针对手机上模型星系遮挡运行记录的问题，先用浏览器测试复现误触，再调整抽屉交互并在 Chromium 和 WebKit 中回归验证。应用运行时可选择内置演示模型或自行配置模型服务。

## License

[MIT](LICENSE)
