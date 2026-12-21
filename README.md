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

## Quick start

From the repository root with Go 1.27.4 or later, run

```sh
go run ./cmd/aura serve
```

Open the **Open PWA** link printed in the terminal. Keep the link private because it contains the workspace access token. On a fresh setup, send a message to try the built-in demo without an API key.

For a live model, set `AURA_API_KEY` before starting Aura. Use `AURA_BASE_URL` and `AURA_MODEL` to select an OpenAI-compatible endpoint and model.

## Status

Aura is currently in early active development.

## License

[MIT](LICENSE)
