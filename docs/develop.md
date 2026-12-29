# 用 Codex 开发，让 Claude Code 独立评审

在本机可信 Git 仓库里运行。需要 Git、Bash、已登录的 Codex 和已配置的 Claude Code，以及 PATH 中的 `codex` 与 `claude-agent-acp`。未指定来源时，两个引擎沿用各自的模型来源和额度。Claude Code 可以连接用户配置的其他模型，评审者的引擎名无法说明实际模型。

## 分别选择开发和评审模型

在运行 Aura 的电脑上打开 **模型星系 → 模型来源 → 开发与评审模型**。分别选择 Codex 开发与 Claude Code 评审使用的来源和模型，保存后对下一次 `aura develop` 生效。两端都可以单独恢复引擎默认配置。这个设置与对话、全局模型和容灾路由相互独立。

Codex 只列出 OpenAI 兼容来源，上游还需支持 Responses。Claude Code 只列出提供 Anthropic Messages 的来源。使用[本机订阅](magpie.md#订阅授权)时，先连接并同步 Magpie，在任务期间保持网关运行。开发前会校验两端的配置。来源被移除或模型下架时，重新选择或用命令行临时覆盖。

以下命令只覆盖本次任务，示例中的模型 ID 需要换成本机实际可用的值。只传其中一个参数，另一端沿用保存的选择。来源 ID 与模型 ID 用第一个冒号分隔，`default` 表示引擎自身的配置。

```sh
./bin/aura develop --codex 'magpie-local:vendor/model' --claude default '补充输入校验测试'
```

`report.json` 的 `models.codex` 和 `models.claude` 记录本次指定的来源 ID 与模型 ID。空值表示由引擎决定。评审和返修期间使用同一份配置。

## 开始一次任务

在已构建 Aura 的源码根目录执行

```sh
go build -o ./bin/aura ./cmd/aura
./bin/aura develop --test 'go test -race -count=1 ./pkg/harness' \
  --out /tmp/aura-review-1 \
  '修复 Codex 主动中断会被当作成功的问题，补充协议级回归测试。'
```

`--repo` 指定本地仓库，默认使用当前目录所属的仓库。起点是已提交的 HEAD。工作区草稿、暂存内容和本地未跟踪文件不参与开发。`--out` 必须是新目录，省略时会打印自动创建的临时目录。默认测试命令为 `go test -count=1 ./...`。

1. Codex 在独立的浅克隆中开发。Aura 禁止升级权限，移除克隆的远端，收集相对于起始提交的完整文本补丁，包含新文件。
2. Aura 在另一份干净副本上重放这个补丁并执行指定的测试。失败时把退出码和测试输出交回 Codex。测试输出最多保留 32 KiB。
3. 测试通过后，Aura 在空目录启动新的 Claude Code 会话。只交付原始需求和完整补丁，禁用工具、项目配置和会话持久化。评审者看不到开发者的解释、之前的评审意见或测试日志。它只能对提供的材料进行静态评审。
4. 需要修改时，Codex 继续在同一开发会话中修复。每次修改都重新测试并由全新评审会话检查。只有同一份补丁同时通过测试和评审才生成 `approved.patch`。

`--max-fixes` 默认允许 2 次修复，可设为 0 到 5，测试失败和评审退回共用次数。`--timeout` 默认 15 分钟，覆盖整个任务。可按 Ctrl+C 中断。空补丁、重复补丁、非 UTF-8 或二进制补丁、超过 96 KiB、引擎异常或无法解析的评审结论都会令命令失败。

## 查看和继续

输出目录有每轮的 `round-N.patch`、`test-N.log` 和记录测试退出码、耗时、补丁 SHA-256、评审意见的 `report.json`。评审鉴权中断后，可用已有候选重新启动。先核对 HEAD 与报告中的 `base`，并检查候选补丁内容。新一轮从当前 HEAD 重放补丁，会重新运行测试和评审。

```sh
./bin/aura develop --patch /tmp/aura-review-1/round-1.patch \
  --test 'go test -race -count=1 ./pkg/harness' \
  '修复 Codex 主动中断会被当作成功的问题，补充协议级回归测试。'
```

通过后可检查补丁，确认需要这些变更再应用。Aura 不会自动合并、提交或推送。

```sh
git apply --stat /tmp/aura-review-1/approved.patch
git apply --check /tmp/aura-review-1/approved.patch
git apply /tmp/aura-review-1/approved.patch
```

**使用边界**　测试命令由本地用户指定，通过 Bash 运行，生成的代码会以本机用户权限执行，能访问运行环境。独立副本仅隔离 Git 改动。请在可信仓库或一次性受控环境中使用。需求、代码补丁和测试失败信息可能发给配置的模型服务。避免在命令、需求或仓库中放入凭据，并妥善保管输出目录。没有开放远程执行端点。

## 本地回归

```sh
go test -race -count=1 -run '^TestDevelop$' ./cmd/aura
```

该用例使用两个本地协议子进程和真实 Git、Bash。固定复现测试失败、修复、评审退回、再次修复、重新测试和新会话通过的顺序，不需要模型凭据。

## Aura 自测案例

以 `ea466e86` 为基线，[原始运行报告](develop-example.json)记录一次补充验收后的真实闭环。Codex 先修复了远端主动中断、缺失状态、未知状态和畸形数据被误判为成功的问题。把新测例单独放回旧版，四个用例均失败。首次评审时发现 ACP 未载入用户的模型路由，修正配置后重放同一份补丁，通过了最初的验收。

随后增加“上一轮的迟到通知不得影响下一轮”的要求，并用 `--patch` 交给新的 Claude Code 会话复审。报告从这里开始。评审由本机 Claude Code 通过 ACP 完成，沿用用户配置的 Kimi 路由。

| 候选补丁 SHA-256 前缀 | Aura 实际执行的测试 | Claude Code 结论 |
| --- | --- | --- |
| `c10e41aad2ce` | `go test -race -count=1 ./pkg/harness` 通过 | 退回。收到旧的结束事件时没有核对轮次 ID |
| `d59591f69017` | Codex 修复并增加连续两轮回归后，同一命令通过 | 新会话复审通过 |

把第二轮的连续轮次测试放回第一版，旧失败会使新轮次误报失败，旧成功会掩盖新轮次的中断。修复后两个场景均通过。可单独重跑这些公开行为测试。

```sh
go test -race -count=1 -run '^TestCodex(TurnCompletion|ConsecutiveTurnCompletion)$' ./pkg/harness
```

这次验证说明流程能够根据补充的验收条件退回、修复和复审。样本量为一次，无法据此估算缺陷发现率、成本或提速比例。
