# Aura 开发记录与工时

**实际总工时待核实。** 当前记录覆盖 2026 年 11 月 30 日至 12 月 25 日的 13 个提交日期，共 33 次提交。

日期取自 Git 作者日期，统计截至 [f5a8a4a](https://github.com/hblovo/aura/commit/f5a8a4a8ff2f4e9ac4212852ef84c58c3d150d3d)。每行列出当天全部提交数和部分代表提交。设计、调试、评审和测试可能发生在提交之外，因此不以提交间隔推算工时。

| 日期 | 提交数 | 主要工作 | 代表提交 | 实际工时 |
| --- | ---: | --- | --- | --- |
| 2026-11-30 | 9 | 初始化仓库和 Go 模块，打通 Agent、会话循环、WebSocket 同步、移动端页面和工作区审批。 | [`69b8bb7`](https://github.com/hblovo/aura/commit/69b8bb7faab5e831298c5fc60b5f2133d6a7d7c0) · [`b8355f5`](https://github.com/hblovo/aura/commit/b8355f5e0233c785fb2b89c3c3bb77622cf99f6a) | 待核实 |
| 2026-12-01 | 2 | 接入模型中心、流式回复与 Codex 执行引擎，修复启动恢复和快照同步。 | [`cb69222`](https://github.com/hblovo/aura/commit/cb69222385e04703c6e104d97f1decdde913aaac) · [`0d53628`](https://github.com/hblovo/aura/commit/0d53628e37f8413093fc5c010f596677f0515622) | 待核实 |
| 2026-12-02 | 6 | 加强日志恢复测试，展示推理过程与轮次耗时，支持 Markdown 和可调宽度的变更面板。 | [`f350f66`](https://github.com/hblovo/aura/commit/f350f6691e4db7a325b6d256f697c65843830e6e) · [`ad6a6ae`](https://github.com/hblovo/aura/commit/ad6a6aee75155ebc326d3eaf46bc8b7e1fbd3f9f) · [`ba9b9a0`](https://github.com/hblovo/aura/commit/ba9b9a07fe9464bccabf2b33b9c5a5a785ec91c5) | 待核实 |
| 2026-12-03 | 1 | 接入 ACP 执行引擎，统一推理强度和模型配置。 | [`0fa507e`](https://github.com/hblovo/aura/commit/0fa507e78838dd99727ed86c37ee50376f3cdbe9) | 待核实 |
| 2026-12-04 | 1 | 加入工作区指令、跨会话记忆、技能和插件安装。 | [`abba681`](https://github.com/hblovo/aura/commit/abba68126e94a785a2a2bcd13ca1ef73530b63c1) | 待核实 |
| 2026-12-05 | 1 | 实现附件、多模态输入、上下文压缩、Hook 和 MCP 工具调用。 | [`4d99ac3`](https://github.com/hblovo/aura/commit/4d99ac37d4ca6f8980efddc6bab6eb5dc188c681) | 待核实 |
| 2026-12-07 | 1 | 实现会话分支、上下文压缩调度、附件接口和插件命令行。 | [`4b08721`](https://github.com/hblovo/aura/commit/4b087218ec9f73633b1057e734e04b5b669c5b44) | 待核实 |
| 2026-12-08 | 1 | 在 Web 端接入附件、运行记录、回退和会话菜单，增加浏览器测试。 | [`30243ac`](https://github.com/hblovo/aura/commit/30243acf67ba7a760a9a1bcce02d7d481d1f8354) | 待核实 |
| 2026-12-09 | 1 | 实现扩展中心、MCP 工具发现和插件启停，覆盖浏览器交互。 | [`ace8856`](https://github.com/hblovo/aura/commit/ace8856c422bf64b28b68f4f41f1c3a88b8e2239) | 待核实 |
| 2026-12-10 | 1 | 实现待处理消息队列接口、移动端编辑与撤回，增加跨端回归测试。 | [`5f9bc31`](https://github.com/hblovo/aura/commit/5f9bc315717dd1d940a5a64e5401d93a1c2eef84) | 待核实 |
| 2026-12-14 | 1 | 优化会话处理、文件日志分页、模型中心和队列交互。 | [`57478f1`](https://github.com/hblovo/aura/commit/57478f1656160b7633fa18a8f4603a73544733db) | 待核实 |
| 2026-12-21 | 5 | 修复断线与草稿恢复，支持重复提交去重、队列重启恢复、历史分页和插件回滚。 | [`9f0175a`](https://github.com/hblovo/aura/commit/9f0175a324f211c87d92eb6b9a9bf1a3537d3097) · [`2a7dc0a`](https://github.com/hblovo/aura/commit/2a7dc0ab71652276f609ef44b8cafb005e2813f7) · [`3640f14`](https://github.com/hblovo/aura/commit/3640f145f6b2ecb51a9b13820e03318abbce2af7) · [`ca90145`](https://github.com/hblovo/aura/commit/ca9014536adb5fb73c6f4d47e0aff4373c40ccef) | 待核实 |
| 2026-12-25 | 3 | 补齐发送回执核对、CI 与容器交付，修复手机面板遮挡并支持搜索切换模型。 | [`e50cbca`](https://github.com/hblovo/aura/commit/e50cbcaa5b83405cb968cf06890bfbbcf83074e5) · [`01cfb12`](https://github.com/hblovo/aura/commit/01cfb124b5c7c4af5d6db963bb1d13f13cc3c606) · [`f5a8a4a`](https://github.com/hblovo/aura/commit/f5a8a4a8ff2f4e9ac4212852ef84c58c3d150d3d) | 待核实 |
| **合计** | **33** | **13 个提交日期** | | **待核实** |

核对工时时按实际工作日期补充个人记录，另列没有提交的工作日。合计只统计已确认的人工投入，自动构建和无人值守的测试等待时间不单独计入。

可在仓库根目录复核提交明细。

```sh
git log --reverse --format="%as %h %s" f5a8a4a
```

[项目首页](README.md) · [项目验收指南](docs/project-review.md)
