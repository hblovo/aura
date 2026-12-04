# 原生 Agent 扩展

Aura 的本机原生循环支持目录规则、Skill、跨会话记忆、Hook 和 MCP。插件可以一起分发 Skill、Hook 和 MCP 服务。设计参照 OpenVaala 的 workspace、skill、hook、mcpclient 和插件加载逻辑。[参考版本 621c93e](https://github.com/VaalaCat/openvaala/tree/621c93e)

## 安装与生效时间

```sh
aura plugin install ./review-tools
```

安装源可以是本机目录或 HTTPS Git 仓库。安装器先在隐藏的临时目录校验内容，再将整个目录发布到用户配置目录的 `plugins/<name>/`。重复安装同名插件会返回错误。配置目录默认是系统用户配置目录下的 `Aura`，macOS 为 `~/Library/Application Support/Aura`。可以设置 `AURA_CONFIG_DIR` 指定独立的扩展和记忆目录；安装命令和服务应使用同一配置目录。

`aura run` 和 `aura serve` 的原生 Agent 在每轮开始时读取配置。运行中的服务会在下一轮看到新安装的插件以及安装目录中的修改。正在执行的工具批次使用本轮已选定的处理器和 MCP 连接。外部 Codex 和 Claude 引擎由各自的宿主管理扩展。

## 规则、技能与记忆

| 来源 | 模型何时看到 | 作用域 |
| --- | --- | --- |
| `~/.agents/AGENTS.md` | 每轮进入模型前 | 当前用户 |
| Git 根到工作区沿途的 `AGENTS.md` | 紧随用户规则，按目录从外到内排列 | 各文件所在目录及其后代；无 Git 根时从工作区开始 |
| 子目录 `AGENTS.md` | 随 `read_file` 返回 | 被读文件所在目录链 |
| `SKILL.md` | 默认展示名称、描述和路径。输入 `/review` 或 `/skill:review` 展开指定正文 | 项目的 `.agents/skills`、`.claude/skills`，用户配置的 `skills`，用户主目录的相应目录，依次去重。插件技能使用 `/插件名:技能名` |
| `user/MEMORY.md` 与 `project/MEMORY.md` | 每轮各载入前 8 KiB | 用户级跨工作区共享，项目级按工作区绝对路径隔离 |

Skill 使用 YAML frontmatter。其中 `description` 必填，`name` 默认取目录名。显式引用按输入顺序去重，未知的 `/skill:名称` 会返回错误。提交时展开的正文和提示类 Hook 输出随该条用户输入一同保存。

模型可通过 `list_dir`、`read_file`、`write_file` 的 `executor: "memory"` 参数访问记忆目录。比如，在 `write_file` 中传入以下参数可让同一项目的其他对话读取这条约定。

```json
{"executor":"memory","path":"project/MEMORY.md","content":"本项目的测试命令是 go test -race ./...。"}
```

## Hook

文件放在用户配置目录的 `hooks/*.yaml`，或放在插件清单的 `hooks` 字段。命令在工作区目录执行，从标准输入接收 JSON，例如工具调用的 `hook_event_name`、`tool_name`、`tool_input`、`tool_use_id` 和 `cwd`。以下配置在调用写文件前拦截操作，并把原因返回给模型。

```yaml
hooks:
  PreToolUse:
    - matcher: write_file
      hooks:
        - type: command
          command: 'echo "本次审查只读" >&2; exit 2'
          on_failure: block
```

| 事件 | 触发时机与结果 |
| --- | --- |
| `SessionStart` | 本次会话运行首次接受原生输入，`source` 为 `startup` 或 `resume`。标准输出可提供附加上下文 |
| `UserPromptSubmit` | 接受普通输入和运行中的补充输入时。可附加上下文或拒绝输入 |
| `PreToolUse` | 每个内置工具或 MCP 调用执行前。支持拒绝或通过 `hookSpecificOutput.updatedInput` 改写参数，既有 bash 审批检查实际执行的命令 |
| `PostToolUse` | 工具执行完成后收到 `tool_response`。附加上下文与该次调用的结果一起返回模型 |
| `Stop` | 模型提交最终回复时。返回 `{"decision":"block","reason":"请再核对结果"}` 可要求继续一次。第二次结束时传入 `stop_hook_active: true` |

每个事件按配置顺序运行命中的命令或可执行脚本。简单工具名支持 `|`，复杂匹配使用 Go 正则。脚本可使用 `script` 和 `args`，默认超时 60 秒。退出码 2 表示拦截；其他执行错误默认记录日志，输入和工具前置 Hook 可配置 `on_failure: block`。返回 `{"continue":false,"stopReason":"原因"}` 可终止本轮。

## MCP

用户配置目录的 `mcp_servers/*.yaml` 每个文件定义一个服务。下面是一个本地 stdio 配置，命令和参数分开传入。

```yaml
id: docs
type: stdio
command: /opt/docs/bin/mcp-server
args: ["--collection", "handbook"]
required: true
startup_timeout_seconds: 10
tool_timeout_seconds: 60
```

远程服务使用 `type: http`（Streamable HTTP）或 `type: sse`，并设置 `url` 和可选的 `headers`。stdio 支持 `env`。三种传输都支持 `tools` 原名白名单、`disabled` 和 `required`。可选服务连接失败会记录告警，必需服务失败会结束该轮。用户单独配置的同 ID 服务优先于插件定义。

连接和发现完成后，模型会收到 `mcp__服务ID__工具名` 和服务端的输入 schema。工具结果通过原始 CallID 进入会话日志。启动超时默认 30 秒，调用超时默认 300 秒。每轮结束时释放该轮创建的连接。

## 插件清单

`.aura-plugin/plugin.yaml` 和 OpenVaala 的 `.openvaala-plugin/plugin.yaml` 支持以下格式。Codex 与 Claude 的 `plugin.json` 可作为技能插件导入。

```yaml
name: review-tools
version: "1.0"
skills: skills
hooks:
  UserPromptSubmit:
    - hooks:
        - type: command
          script: hooks/review-context
mcp_servers:
  - id: docs
    type: stdio
    command: ${AURA_PLUGIN_ROOT}/bin/docs-mcp
```

`skills/review/SKILL.md` 安装后可用 `/review-tools:review` 引用。插件里的脚本路径相对插件根目录，stdio 配置可使用 `${AURA_PLUGIN_ROOT}` 或 `${OPENVAALA_PLUGIN_ROOT}`。
