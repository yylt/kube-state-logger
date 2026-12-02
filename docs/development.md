# 开发、CI 与 E2E

## 本地检查

需要 Go 1.26+、Make、Bash、Python 3；race 检查需要 C 编译器。

```sh
make build          # 静态二进制
make ci             # 格式、依赖、vet、单元测试、race、构建及配置校验
make benchmark      # 合成回放，不是容量验收
```

完整目标见 [Makefile](<../Makefile>)。覆盖率输出到 `artifacts/coverage.out`；不要提交凭证、本地配置或测试产物。

## 容器与 E2E

需要 Docker、kind v0.33.0、kubectl 和 Python 3；默认 Kubernetes v1.36.4。运行镜像使用 BusyBox，默认 `GOPROXY=https://goproxy.cn,direct`。

```sh
make image
make e2e
# 显式指定 Docker Hub 镜像地址：
make e2e GO_IMAGE=docker.io/library/golang:1.26.0-bookworm \
  RUNTIME_IMAGE=docker.io/library/busybox:1.36 \
  KIND_NODE_IMAGE=docker.io/kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
# 保留专用集群供调试，结束后自行删除：
make e2e KEEP_E2E_CLUSTER=true
```

支持 `IMAGE`、`GO_IMAGE`、`RUNTIME_IMAGE`、`GOPROXY`、`KIND`、`KUBECTL`、`KIND_CLUSTER_NAME` 覆盖。Rootless Docker 需要 cgroup v2 和 CPU、memory、pids 委派；以下三项必须为 true：

```sh
docker info --format 'Memory={{.MemoryLimit}} Pids={{.PidsLimit}} CPUShares={{.CPUShares}}'
```

E2E 创建专用 kind 集群、加载镜像并部署双副本，验证基线、Node Diff、Event delta 和 Lease 切主。使用临时 kubeconfig，不修改当前 context，拒绝复用同名集群；默认退出清理，诊断保存在 `artifacts/e2e`。

容器自带配置可独立校验：

```sh
docker run --rm --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges kube-state-logger:e2e \
  -config /etc/kube-state-logger/config.yaml -check-config
```

## CI 与依赖维护

- [CI](<../.github/workflows/ci.yml>)：执行 `make ci`。
- [E2E](<../.github/workflows/e2e.yml>)：执行 `make e2e` 并上传诊断。
- [镜像发布](<../.github/workflows/image.yml>)：版本 tag 或手动触发后发布 GHCR；本地推送需显式执行 `make image-push IMAGE=...`。
- [Dependabot](<../.github/dependabot.yml>)：提交依赖更新 PR，不自动合并。

三个 Kubernetes 客户端模块保持同版本；Go 升级同步模块、Dockerfile 和 CI，kind/kubectl/节点版本同步更新。依赖变更后运行 `make ci` 和 `make e2e`。已执行结果与未验收范围见 [验证记录](<validation.md>)。
