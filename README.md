<div align="center">

<img src="assets/logo.svg" width="96" height="96" alt="Aura Logo" />

# AURA

**One Agent. Any Device. Anywhere.**

*Agent Unified Runtime Anywhere* — A unified, self-hosted AI agent runtime that connects your models, tools, and devices.

</div>

---

## Overview

**Aura** decouples the **Agent Control Loop**, **Tool Execution**, and **User Interfaces** into a clean, self-hosted architecture:

- **Unified Runtime**: A single Go binary (`aura serve`) manages live conversations, streaming output, input queues, and tool orchestration.
- **Any Device, Anywhere**: Seamlessly sync the same live session across your terminal, desktop browser, and mobile PWA (iOS & Android) without losing state.
- **Portable Storage**: Conversations are stored as append-only JSONL logs with a rebuildable SQLite index, keeping all data local and easy to migrate.
- The native agent loads layered instructions, skills and shared memory, runs lifecycle hooks, and calls MCP tools over stdio, HTTP, or SSE. Install a plugin with `aura plugin install ./my-plugin`. [Extension guide](design/native-extensions.md)

## Status

Aura is currently in early active development.

## License

[MIT](LICENSE)
