# Aura 的持续交付

PR 和 main、v* 标签都会跑 Go vet、竞态检测、Chromium 和 WebKit 浏览器测试、Kustomize 渲染及容器冒烟测试。只有 main 和 v* 在验证成功后发布 AMD64、ARM64 镜像。GitHub Actions 将 GHCR 多架构镜像摘要写入独立的部署分支。Argo CD 从 Git 拉取，GitHub 不持有集群凭据。

| 来源 | 目标分支 | 命名空间 |
| --- | --- | --- |
| main | gitops-staging | aura-staging |
| v* 标签 | gitops-production | aura-production |

## 本机检查

在仓库根目录运行以下命令。浏览器测试依赖锁定的 Playwright 版本。

```sh
go vet ./... && go test -race ./...
(cd tests/browser && npm ci && npx playwright install chromium webkit && npm test && AURA_BROWSER=webkit npm test)
docker buildx build --load -t aura:local-ci .
bash deploy/smoke.sh aura:local-ci
kubectl kustomize deploy/staging
kubectl kustomize deploy/production
```

## 首次启用

1. 在 GitHub 为 production 环境配置审批和标签保护，限制 v* 的创建权限。允许 Actions 写入 packages 和两个 gitops 分支。首次发布会自动创建对应分支。迁移仓库时同步更换工作流、两个 overlay 和 Argo CD 里的仓库地址。
2. 确认目标集群有默认 StorageClass 和 Argo CD。私有 Git 仓库需要先在 Argo CD 设置只读访问。私有 GHCR 镜像需在对应命名空间给 default ServiceAccount 配置 imagePullSecrets。不要把凭据提交到 Git。
3. 确认 kubectl 上下文。main 发布成功后执行以下命令。首次生产标签发布后，用 production 替换 staging 单独执行。Application 只安装一次，之后由 Argo CD 同步。

```sh
kubectl config current-context
kubectl apply -f deploy/staging-argocd.yaml
kubectl -n argocd get application aura-staging
kubectl -n aura-staging rollout status deployment/aura --timeout=180s
kubectl -n aura-staging port-forward svc/aura 8790:8790
```

在另一终端执行 `curl -fsS http://127.0.0.1:8790/api/v1/health`。打开 http://127.0.0.1:8790 ，私下执行 `kubectl -n aura-staging exec deploy/aura -- cat /workspace/.aura/token` 获取登录令牌。不要将输出贴到日志、截图或公开演示中。

服务默认仅在集群内可见。Aura 能操作工作区，公开演示应使用独立的受限沙箱、HTTPS 和访问控制，勿暴露真实工作区。默认使用演示模型。可选 Secret aura-model 可提供 AURA_API_KEY、AURA_BASE_URL、AURA_MODEL，更新后重启 Pod 生效。容器只预装基础 shell 和 Git，额外的 MCP 工具需要加入镜像。

## 数据和回滚

每个环境各用一个独立的 5 Gi PVC。单副本 Recreate 在更新时会短暂停机，避免同时写同一会话目录。发布前备份卷，特别是涉及存储格式变化时。不要删除命名空间。回滚时在对应部署分支恢复上个可用提交的 aura.yaml 并提交，让 Argo CD 同步。回滚镜像不会恢复卷内数据。

如果部署分支已经更新但 Pod 不健康，检查 Argo CD 的同步状态、PVC 绑定和 Pod 事件。Actions 的成功仅表示期望配置已发布。
