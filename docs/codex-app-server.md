# 在 Codex 中连接 Aura

先在目标工作区启动 Aura。下面的服务仅允许本机访问，普通浏览器、Codex 和 Web 客户端都操作这一个工作区。

```sh
aura serve --addr 127.0.0.1:8790 --no-local-auth
```

如果已启用访问令牌，在启动客户端的终端中将 `AURA_TOKEN_FILE` 指向该服务的令牌文件。自定义端口用 `AURA_URL=http://127.0.0.1:8799` 指定。客户端仅接受 HTTP 回环 IP，拒绝重定向。

## macOS Desktop（实验性）

保存工作并完全退出桌面应用后，从独立终端执行 `aura codex app`。启动器使用 macOS 的应用标识定位安装在 /Applications 的客户端，给本次启动传入 `CODEX_CLI_PATH`，打开运行时的工作区。已有实例运行时会拒绝接管。只有收到客户端初始化确认后，终端才报告已连接。正常退出再从应用图标启动即可恢复常规后端。

不同版本的 Desktop 对外部后端的支持可能不同。组织设置、登录和设备策略仍由桌面应用管理。遇到“无法加载组织设置”时请先在常规客户端核对组织连接，无需在 Aura 更换模型密钥。不要让同一工作区的多个服务同时写入日志。

## Codex CLI

支持从 stdio 启动 `aura app-server`，也可以建立供一次连接使用的私有 Unix socket。下面的例子使用本机已安装的 `codex`。

```sh
dir=$(mktemp -d)
aura app-server --listen "unix://$dir/aura.sock" &
server=$!
while [ ! -S "$dir/aura.sock" ] && kill -0 "$server" 2>/dev/null; do sleep 0.1; done
codex --remote "unix://$dir/aura.sock"
wait "$server"
rmdir "$dir"
```

用 `codex exec --remote "unix://$dir/aura.sock" -m builtin/default "介绍这个工作区"` 可替换上面的交互命令。非交互客户端可能自动拒绝审批。Unix 监听目录应为当前用户私有。

## 使用范围

- Web 输入框旁的选择器和 Codex 的 `model/list` 共用可用引擎目录。每个模型由引擎、来源和原始模型 ID 定位，默认项使用该引擎的配置。Web 保留完整模型星系和引擎管理。切换只更新该对话。
- 支持文本输入、流式回复、工具记录、一次性审批、列出和恢复对话、改名、分支、压缩、补充与中断。Aura 负责执行、工作区访问和审批策略。Codex 提供的沙箱配置不会在 Aura 建立额外隔离。只连接受信任的工作区。
- 图片和附件使用 Web 发送。临时线程、归档、插件市场和动态工具注册未接入。切换引擎后，目标引擎可以收到[必要的历史上下文](../design/conversation-context.md)。
