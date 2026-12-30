# Aura 与 Magpie 本机网关

在运行 Aura 的电脑上点击首页的 **使用 Magpie**，或打开 **模型星系 → 模型来源**。Aura 会先识别已经在运行的本机 Magpie。如果端口空闲，完整发行包会启动随包提供的独立网关。原生 API、手动配置的远程 Magpie 和自定义模型来源都可以继续使用。

## 首次使用

1. 解压对应平台的发行包，保留 `aura` 和 `libexec/magpie` 的相对位置。从要工作的目录运行 `/path/to/aura serve`，打开终端打印的本机链接。
2. 点击 **使用 Magpie**，按名称或完整模型 ID 搜索，点选模型即可返回输入框。首页选择会更新全局默认模型，已有兼容对话中默认只切换当前对话。仅打开列表不会切换模型。
3. 如果目录为空，选择 **登录 ChatGPT** 或 **登录 Claude**。登录后仍为空时，在 Magpie 中启用对应来源。没有安装桌面版时，可以在发行包目录运行 `./libexec/magpie provider --help` 查看上游提供的配置命令。网关本身不附带账号或额度。完成配置后点 **••• → 刷新模型**。
4. 手机连接同一个 Aura 服务即可使用已配置的模型。连接、同步和停止网关只允许从运行 Aura 的本机直接操作。无需把网关端口开放给手机。

## 订阅授权

完整发行包支持 ChatGPT 和 Claude 订阅。在运行 Aura 的电脑上打开 **使用 Magpie**（已显示模型时点 **添加账号**），选择账号类型并在本机浏览器完成登录。Claude 需要已安装 Claude Code，并需先阅读并确认 Magpie 提示的账号限制风险。一次只能等待一项授权，最长四分钟。取消或关闭面板会结束等待，已经完成的登录仍由 Magpie 管理。

授权成功后自动连接并同步。授权账号和启用模型是两个步骤。如果目录中没有预期的模型，请在 Magpie 检查账号和来源开关，然后点 **••• → 刷新模型**。在[开发与评审模型](develop.md#分别选择开发和评审模型)中可以为两个引擎分别选用同步后的模型。

如果浏览器没有自动打开、需要手动粘贴回调，或使用无桌面的 Linux，先取消页面上的等待，再在发行包目录运行对应命令并按 Magpie 提示操作。完成后手动连接或同步。

```sh
./aura subscription login codex
./aura subscription login claude
```

授权链接、回调和订阅凭据由 Magpie 处理。不要把授权码发到对话中。通过 Aura 停止网关不会撤销订阅授权。

## 运行行为

- 默认读取 `~/.config/magpie/settings.json` 中的端口，设置了 `XDG_CONFIG_HOME` 时以该目录为准，默认端口为 `3425`。通过 `/api/hello` 核对身份后才读取 `/v1/models`。端口被其他服务占用时保留该服务并返回错误。
- 首次成功同步非空目录后保存来源。后续启动 Aura 时会恢复连接，在线期间每分钟刷新一次目录。手动点 **••• → 刷新模型** 可立即刷新。模型来源页每 10 秒检查一次状态。
- 空目录、连接失败、同步时来源被编辑或删除，或者当前模型及路由仍引用已下架的模型时，保留已有配置。先调整相关选择或路由再同步。
- 只有 Aura 启动的进程才显示 **停止内置网关**。手动停止后，定时同步和重新打开列表都不会重启该进程。点击 **重新连接** 或重启 Aura 可恢复已保存的来源。退出 Aura 会回收本次启动的网关。复用独立运行的 Magpie 时，其生命周期由用户管理。
- 网关和桌面版使用本机用户的 Magpie 配置。Aura 只读端口配置，通过网关获取可用模型，无需导入上游账号凭据。网关自身的设置和账号仍由 Magpie 管理。云端 Aura 的回环地址指向云端实例，不能直接访问个人 Mac。

## 源码构建和验证

在仓库根目录运行以下命令。需要 Go、Bash、curl、tar 和 shasum。

```sh
bash scripts/build-bundle.sh
name="aura-$(go env GOOS)-$(go env GOARCH)"
tar -xzf "dist/$name.tar.gz" -C dist
(cd "dist/$name" && shasum -a 256 -c SHA256SUMS)
"./dist/$name/aura" serve
```

[构建脚本](../scripts/build-bundle.sh)锁定上游提交及源码归档 SHA-256。可用 `MAGPIE_ARCHIVE` 指向同一份本地归档，校验仍会执行。升级时一起更新版本、提交和校验值。回滚时替换整套发行包。上游的 MIT 许可、第三方声明和版本信息位于包内 `licenses/magpie/`。普通 `go run` 或单独构建 Aura 仍可复用运行中的 Magpie，自动拉起网关需要完整发行包。

[打包工作流](../.github/workflows/bundle.yaml)在 macOS 和 Linux 上生成可下载的构建产物并检查网关生命周期。以下命令在本机运行隔离测试，浏览器测试需先安装仓库的 Playwright 依赖和相应内核。

```sh
export AURA_TEST_BINARY="$PWD/dist/$name/aura"
AURA_MAGPIE_BINARY="$PWD/dist/$name/libexec/magpie" go test -race -count=1 -run Magpie ./pkg/modelhub
AURA_TEST_BUNDLE=1 node --test --test-name-pattern=Magpie tests/browser/extensions.test.mjs
```

对已有实例做目录比对时，额外设置 `AURA_REAL_MAGPIE_PORT=3425`，按本机实际端口调整。用例使用独立 Aura 配置，检查完整模型 ID 列表与外部实例保护，不发送模型推理请求。
