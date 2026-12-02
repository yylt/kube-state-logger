# 开发、CI 与 E2E

## 统一 Make 入口

需要 Go 1.26+、GNU Make、Bash、Python 3（E2E 校验器自检）；race 目标需要 C 编译器。

```sh
make help
make build          # 静态二进制 bin/kube-state-logger
make fmt            # 修改源码格式
make ci             # 格式检查、依赖校验/tidy diff、vet、test、race、构建、配置校验
make benchmark      # 短合成回放，不是集群容量验收
```

`make ci` 不依赖 Git、Docker 或 Kubernetes，不会改写 Go 模块文件；覆盖率位于 artifacts/coverage.out。支持 `GO`、`ARTIFACTS` 覆盖。构建及测试输出已忽略，不要提交本地 kubeconfig 或 configs/local*.yaml。

## kind 真实集群 E2E

需 Docker daemon、kind、kubectl、Python 3；建议与工作流使用一致的 kind v0.33.0 和 Kubernetes v1.36.4；默认节点镜像 digest 依据 [kind 官方发布](https://github.com/kubernetes-sigs/kind/releases/tag/v0.33.0) 固定。不要把 HTTP fixture 测试称作 E2E。

```sh
make e2e
# 自定义镜像、集群名、节点版本：
make e2e IMAGE=kube-state-logger:dev KIND_CLUSTER_NAME=ksl-local \
  KIND_NODE_IMAGE=kindest/node:v1.36.4
# 调试时保留新建的集群：
make e2e KEEP_E2E_CLUSTER=true
```

`make e2e` 先调用 `make image`，再运行隔离的真实集群测试：创建专用 kind 集群、加载本地镜像、创建 ConfigMap 并部署双副本，校验基线、Node label Diff、Event 聚合 delta 与 Lease 切主。脚本使用临时 kubeconfig，不接触当前 kubectl context；同名集群已存在则拒绝继续，不会删除既有集群。默认退出时清理自己创建的集群，诊断保存在 artifacts/e2e。保留集群时，按脚本打印的 kubeconfig 路径调查；结束后显式删除对应专用集群。E2E 只证明冒烟行为，不认证目标规模、所有 Kubernetes 版本或日志 Agent 链路。

```sh
make image IMAGE=ghcr.io/OWNER/kube-state-logger:dev
# 推送必须显式执行（需要预先登录 registry）：
make image-push IMAGE=ghcr.io/OWNER/kube-state-logger:dev
```

## GitHub Actions

- [CI](<../.github/workflows/ci.yml>)：PR、main/master push、手动触发，直接执行 `make ci`，上传覆盖率。
- [E2E](<../.github/workflows/e2e.yml>)：同样触发，安装 kind/kubectl 后执行 `make e2e`，始终尝试上传诊断。
- [Container image](<../.github/workflows/image.yml>)：`v*` tag 或手动触发，调用 `make image image-push`，推送 GHCR；tag 使用版本名，手动运行使用完整提交 SHA。当前仅构建 runner 原生 linux/amd64，不伪称多架构。仅此 job 授予 packages:write。

PR 工作流均只读 contents，不使用 pull_request_target、不向 fork PR 提供发布凭证。合并保护建议要求 CI/checks 和 E2E/kind；不启用自动合并。镜像 workflow 手动触发也会发布镜像，需限制有仓库写权限的操作者。

## 依赖升级

[Dependabot](<../.github/dependabot.yml>) 每周检查 Go modules、GitHub Actions 和 Docker 基础镜像，创建 PR，不直接修改默认分支。三个 Kubernetes 客户端模块归为一组，升级后仍需人工核对版本一致、Go 最低版本与服务端兼容性，不能只看自动分组。kind CLI / kubectl / kind 节点版本在 E2E 工作流和 Makefile 中显式固定，升级时一起修改并执行 E2E；go install 内嵌工具版本不由 Dependabot Go module 更新自动覆盖。

手工升级流程：

```sh
# 将三个模块升级至同一个经评估版本（示例保留当前版本）：
go get k8s.io/api@v0.36.4 k8s.io/apimachinery@v0.36.4 k8s.io/client-go@v0.36.4
go mod tidy
make ci
make e2e
```

Go toolchain 升级需同时核对 go.mod、Dockerfile 与 workflow；依赖 PR 应保留测试证据，不对所有模块直接 `go get -u ./...` 后无审查合并。

## 本次本地验证

已执行 `make ci`（含完整普通测试/race/vet/静态构建/配置校验）、脚本自检及 actionlint v1.7.7（未安装 ShellCheck/Pyflakes，未执行这两项外部检查）。工作流尚未在 GitHub 执行。容器构建拉取基础镜像成功后停留在容器内 `go mod download` 长时间无进展，已手动停止；因此本次没有完成 `make e2e`，也未创建测试集群。不能把脚本语法/JSON自检视为真实 E2E 通过。在网络可用的 runner 上需以 `make e2e` 结果完成验收。

## License

本项目采用 [Apache License 2.0](<../LICENSE>)。
