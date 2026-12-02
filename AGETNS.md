# kube-state-logger 开发指南

本文面向参与开发的人员与编码代理；命令均在项目根目录执行。详细背景见 [README](<README.md>)、[开发指南](<docs/development.md>) 和 [运维说明](<docs/operations.md>)。

## 项目概览（Project overview）

kube-state-logger 是 Go 编写的 Kubernetes 状态日志采集器，通过 List/Watch 观察 Node 与 `events.k8s.io/v1` Event，输出 JSON Lines 或单行 txt。它不是 Kubernetes Audit Logs，不提供操作者信息，也不保证捕获每次中间修改。

- [cmd/kube-state-logger](<cmd/kube-state-logger/main.go>)：命令行入口、配置加载、Kubernetes 客户端、HTTP 服务和信号处理。
- [internal/config](<internal/config/config.go>)：严格 YAML 配置解析与校验。
- [internal/collector](<internal/collector/run.go>)：List/Watch、Lease 选主、队列、基线与处理生命周期。
- [internal/node](<internal/node/node.go>)、[internal/event](<internal/event/event.go>)：Node 投影与 Diff、Event 缓存和聚合计数。
- [internal/filter](<internal/filter/filter.go>)：CEL 编译和过滤。
- [internal/output](<internal/output/output.go>)：有界队列、输出调度和日志编码；[internal/telemetry](<internal/telemetry/telemetry.go>)：指标与健康检查。
- [默认配置](<configs/default.yaml>)、[部署清单](<deploy/kubernetes.yaml>)：运行默认值与 RBAC 权限。

默认采用 Lease 主备，仅 leader 采集；关闭选主时应使用单副本。Node/Event 初始 List 默认只建立基线。过滤只影响输出，不影响基线与计数。系统没有 WAL、ACK 或跨重启补偿，不承诺 exactly-once；不要把 stdout 写入成功视为下游持久化成功。

## 构建与测试命令（Build and test commands）

基础环境：Go 1.26+（以 [go.mod](<go.mod>) 为准）、GNU Make、Bash；脚本校验需要 Python 3，race 检测需要 C 编译器。统一入口为 [Makefile](<Makefile>)。

```sh
make help           # 列出目标
make build          # 构建静态二进制 bin/kube-state-logger
make config-check   # 构建并校验默认 YAML/CEL，不访问 API Server
make fmt            # 使用 gofmt 格式化 Go 源码（会修改文件）
make fmt-check      # 只检查格式
make test           # 单元及 HTTP 协议 fixture 测试，生成覆盖率
make race           # Go race detector
make vet            # Go 静态分析
make verify-mod     # 模块完整性与 tidy 差异检查，不改写模块文件
make scripts-check  # E2E shell 语法与 Python 校验器自检
make ci             # 与 GitHub CI 相同的完整本地检查
make benchmark      # 短合成回放，不是集群容量认证
```

`make ci` 不需要 Docker 或 Kubernetes，但依赖未缓存时仍可能需要下载。覆盖率写入 `artifacts/coverage.out`，可通过 `ARTIFACTS` 改变输出目录。

容器与真实集群测试：

```sh
make image IMAGE=kube-state-logger:dev
make e2e                          # 默认先构建镜像，再创建隔离 kind 集群
make e2e KEEP_E2E_CLUSTER=true     # 调试时保留新建的集群
# 仅在明确需要发布且已登录 registry 时执行：
make image-push IMAGE=registry.example.com/observability/kube-state-logger:dev
```

E2E 需要 Docker daemon、kind、kubectl 和 Python 3。工具版本、镜像和集群名覆盖方式见 [开发指南](<docs/development.md>)；不要为本地验证推送镜像或操作生产集群。

## 代码风格指南（Code style guidelines）

- 遵循现有 Go 包边界、命名及错误处理习惯，使用 `gofmt`，提交前运行 `make fmt-check`。优先小范围修改，不做与任务无关的重构或引入不必要的依赖。
- 业务逻辑放在对应的 `internal` 包；命令入口保持启动与生命周期编排职责。错误应返回调用方并由现有诊断通道处理，避免散落的直接 stdout 日志破坏业务输出。
- 保持 JSON/txt 单行、稳定排序及包含换行的最终字节大小限制；业务与内部标记走 stdout，诊断走 stderr。修改字段、CEL 变量、默认值或输出语义时，同步用户文档、配置与相关测试。
- 并发修改应明确状态所有权、锁或 channel 的同步关系以及取消、排空行为；保留队列和缓存的资源边界，不引入无界积压或吞掉丢弃指标。
- 测试放在同包的 `*_test.go`，沿用标准库 `testing` 和已有 fixture；测试名使用 `TestXxx`，基准使用 `BenchmarkXxx`。优先可重复、有明确断言的测试。
- 依赖变更保持三个 Kubernetes 客户端模块版本一致；Go toolchain 升级同时核对 [go.mod](<go.mod>)、[Dockerfile](<Dockerfile>) 和 [CI 工作流](<.github/workflows/ci.yml>)。不要无审查批量升级所有依赖。

## 测试说明（Testing instructions）

1. 开发中先运行受影响包的测试，例如：

   ```sh
   go test -mod=readonly -count=1 ./internal/config ./internal/filter
   go test -mod=readonly -count=1 ./internal/collector -run Test
   ```

2. 行为修改应补回归测试：配置严格校验、Node 基线/Diff、Event delta、CEL 过滤与基线独立性、重连/选主、队列满丢弃、阻塞 writer、大小边界和指标。并发改动必须关注 `make race`。
3. 提交代码前执行 `make ci`；涉及部署、RBAC、List/Watch、Lease 或端到端输出时，再执行 `make e2e`。仅文档修改核对路径、命令和实现一致性即可；未执行的检查应明确说明，不能声称通过。
4. [E2E 脚本](<hack/e2e.sh>) 使用临时 kubeconfig，不接触当前 kubectl context；拒绝复用已存在的同名集群，默认只清理自己创建的集群。诊断保存在 `artifacts/e2e`。使用保留选项后，由开发者显式清理对应专用集群。
5. HTTP fixture、单元测试和合成回放不是实际 API Server E2E，也不能证明生产容量或日志 Agent 的持久化链路。20,000 Node、5,000 Event/s 等只是待验证目标；报告应区分已执行结果和未验收项，参照 [验证记录](<docs/validation.md>)。

## 安全注意事项（Security considerations）

- **最小权限**：Node 和 `events.k8s.io` Event 只需 `list/watch`；选主仅需指定 namespace 内 Lease 的 `get/create/update`。不要为便利授予 cluster-admin、Node/Event 写权限或 Secret 读取权限。关闭选主时可移除 Lease Role/RoleBinding。
- **凭证保护**：默认使用 in-cluster 身份，本地通过配置显式指定 kubeconfig。不要提交 kubeconfig、token、私钥或带凭证的本地配置；测试产物与诊断共享前应检查敏感内容。不要将真实集群凭证写入 fixture。
- **日志隐私**：默认收集全部 Node labels/annotations，Event 消息也可能携带敏感信息。当前不支持 key 级脱敏；通过 fields 排除整个字段或由受信任下游脱敏。CEL 是过滤器，不是脱敏转换器。日志存储需设置访问控制和保留策略。
- **网络暴露**：HTTP 默认监听 `:8080`，`/metrics`、`/livez`、`/readyz` 没有内建认证或 TLS；通过 NetworkPolicy、受信任代理或网络边界限制访问，不直接暴露到公网。
- **容器加固**：保留 [部署清单](<deploy/kubernetes.yaml>) 中非 root、只读根文件系统、禁止提权、丢弃全部 capabilities 和 RuntimeDefault seccomp 配置。生产镜像固定 digest，按资源测量配置内存与 CPU，避免无界缓存导致 OOM。
- **输入与可观测性**：保留严格配置解析、启动前 CEL 校验和输出大小限制；避免把对象 UID/name、消息或表达式原文用作指标标签，防止敏感信息泄露和高基数资源耗尽。
- **发布与验证边界**：镜像推送需明确执行；不要在不可信 PR 中暴露发布凭证。依赖和容器升级先审查再运行 CI/E2E。对真实集群的部署、扩缩容及删除操作必须明确目标，不能把开发冒烟测试用于生产。
