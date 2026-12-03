# kube-state-logger

## 项目介绍

kube-state-logger 通过 Kubernetes List/Watch 观察 Node 状态变化与 `events.k8s.io/v1` Event，输出 JSON Lines 或单行 txt，便于接入现有日志采集链路。

项目仓库：[yylt/kube-state-logger](https://github.com/yylt/kube-state-logger)。它不是 Kubernetes Audit Logs：不提供操作者信息，也不保证捕获每次中间修改。

- 默认 Lease 主备，仅 leader 采集；关闭选主时建议单副本。
- Node/Event 初始 List 默认只建立基线；CEL 过滤只影响输出，不影响基线和计数。
- stdout 输出业务日志，stderr 输出诊断；队列与记录大小有界，满时丢弃新记录。
- 无 WAL、ACK 或跨重启补偿，不承诺 exactly-once；stdout 写入成功不等于下游持久化成功。
- 默认收集全部 Node labels/annotations，可能包含敏感信息；不支持 key 级脱敏。

## 快速入门

### 1. 构建与检查

准备 Go（版本遵循 [go.mod](<go.mod>)）、Make 和 Bash；容器构建需要 Docker，多架构发布需要 Buildx。

```sh
git clone https://github.com/yylt/kube-state-logger.git
cd kube-state-logger
make build
make config-check
make ci
```

[默认配置](<configs/default.yaml>) 使用 in-cluster 凭证；本地运行请复制配置并设置 `kubeconfig`。配置严格校验，修改后需重启。

### 2. 构建和发布镜像

```sh
# 单架构：docker build，仅本地构建
make docker-build GOARCH=amd64 TAG=dev

# 登录 ghcr.io 并确认有对应包写权限后，选择一种发布方式：
make docker-push GOARCH=amd64 TAG=v0.1.0-amd64
# 或发布统一多架构标签（amd64 + arm64）：
# make docker-buildx TAG=v0.1.0
```

默认镜像为 `ghcr.io/yylt/kube-state-logger:<TAG>`，可通过 `REGISTRY` 或 `IMAGE` 覆盖。`image` / `image-push` 保留为本地构建/仅推送入口。不同架构的独立镜像应使用不同标签，且须匹配运行节点架构。

### 3. Kubernetes 部署

先审阅 [部署清单](<deploy/kubernetes.yaml>) 的权限、资源与 namespace。下面只渲染临时安装文件，不修改仓库模板；请填写实际推送镜像，生产环境使用真实 digest。

```sh
export IMAGE='ghcr.io/yylt/kube-state-logger:REPLACE_WITH_REAL_TAG'
kubectl -n kube-system create configmap kube-state-logger \
  --from-file=config.yaml=configs/default.yaml --dry-run=client -o yaml | kubectl apply -f -
INSTALL_YAML="$(mktemp)"
sed "s|ghcr.io/yylt/kube-state-logger:latest|$IMAGE|g" deploy/kubernetes.yaml > "$INSTALL_YAML"
kubectl apply -f "$INSTALL_YAML"
kubectl -n kube-system rollout status deployment/kube-state-logger
```

HTTP 默认监听 `:8080`，指标和健康接口无内建认证/TLS，需限制网络访问。选主关闭时配置单副本；更改 namespace 时须同步选主配置和 RBAC。详细操作见 [运维说明](<docs/operations.md>)。

## Kubernetes 兼容性

| 功能 | 集群要求 |
| --- | --- |
| Node 状态采集 | `core/v1` Node 的 List/Watch 权限 |
| Event 采集 | `events.k8s.io/v1` Event API，不提供 `core/v1` Event 回退 |
| 默认主备选主 | `coordination.k8s.io/v1` Lease API，namespace 内 get/create/update 权限 |
| 部署 | 支持所提供 Deployment、RBAC、探针及容器安全配置 |

最低 Kubernetes 版本尚未完成集群兼容性验收；不能把 Go 客户端版本或 CI 的 kind 节点版本视为最低版本要求。真实部署、Lease 故障切换和日志 Agent 链路的验证范围见 [验证记录](<docs/validation.md>)。

## 开发路线

- [x] Node 投影与差异、Event 聚合计数、CEL 过滤。
- [x] JSON/txt 输出、有界队列、诊断、指标和健康检查。
- [x] Lease 选主、部署清单、单元测试与 kind E2E 入口。
- [ ] 补齐 Kubernetes 版本兼容矩阵及真实日志采集链路验收。
- [ ] 验证真实 API Server、故障切换和大规模场景的容量与丢失边界。

20,000 Node、5,000 Event/s 等为待验证目标，不是容量保证。应用没有排空超时，stdout 阻塞可能使退出无限等待；SIGTERM 最终依靠 Pod 宽限期兜底。开发命令与 E2E 使用说明见 [开发指南](<docs/development.md>)，勿将冒烟测试用于生产集群。

## 参考文档

- [默认配置](<configs/default.yaml>)
- [部署清单](<deploy/kubernetes.yaml>)
- [开发指南](<docs/development.md>)
- [运维说明](<docs/operations.md>)
- [验证记录](<docs/validation.md>)
- [Apache-2.0 许可证](<LICENSE>)

## 联系我们

问题反馈和功能建议请提交 [GitHub Issue](https://github.com/yylt/kube-state-logger/issues)。不要在公开 Issue 或日志中提交 kubeconfig、Token、私钥或敏感集群数据。

## 贡献者

感谢所有参与开发、测试、文档与问题反馈的贡献者，名单见 [GitHub Contributors](https://github.com/yylt/kube-state-logger/graphs/contributors)。欢迎提交 Issue 和 Pull Request；提交前执行 `make ci`，并说明变更范围、已执行验证和未验证边界。
