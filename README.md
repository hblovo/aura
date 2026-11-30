# AURA

**A**gent **U**nified **R**untime **A**nywhere — A self-hosted Go AI agent runtime with a mobile-first PWA (no Apple Developer certificate required) and multi-client real-time sync.

## Vision

Decouple the **Agent Control Loop**, **Tool Execution**, and **User Interfaces** so you can run a single Go binary on your PC and seamlessly continue coding from your iPhone (via PWA + Tailscale HTTPS), browser, or terminal.

- **Single Binary Runtime (Go)**: Centralized conversation state, single-owner session event loop, WebSocket JSON-RPC API, and embedded PWA frontend (`go:embed`).
- **Mobile-First PWA for iOS & Android**: Fullscreen home-screen experience with real-time streaming, Steer/Queue/Interrupt flow control, vertical Git Diff review, one-tap dangerous command approval, and Web Push notifications.
- **Portable Event-Sourced Storage**: Append-only JSONL logs per conversation as the single source of truth + rebuildable SQLite index.
- **Extensible Execution & Ecosystem**: Pluggable `Workspace` abstraction (`local` + optional `ssh`), `AGENTS.md`, `SKILL.md`, `PreToolUse` hooks, MCP client, and subagent orchestration.

## Roadmap (8 Weeks)

- **Phase 1 (Week 1–3)**: Core `Item` model, JSONL + SQLite storage, `LocalWorkspace` & built-in tools, streaming LLM loop, WebSocket Runtime, and initial iOS PWA sync.
- **Phase 2 (Week 4–6)**: Mobile Git Diff review & commit, `PreToolUse` mobile approval cards, iOS Web Push notifications, Steer/Queue/Interrupt flow control, and 80%/20% context compaction.
- **Phase 3 (Week 7–8)**: MCP client, `AGENTS.md` / `SKILL.md`, subagent tree (`spawn_agent`), optional `SSHWorkspace`, single-binary packaging, and docs.

## License

[MIT](LICENSE)
