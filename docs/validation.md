# 验证记录

## 已通过

2026-12-02，Linux/amd64、Go 1.27.4；真实集群为 kind v0.33.0 / Kubernetes v1.36.4。

- `make ci`：格式、依赖完整性、vet、单元测试、race、静态构建及默认配置校验。
- BusyBox 镜像构建，以及非 root、只读文件系统、无网络、丢弃 capabilities 下的配置校验。
- `make e2e`：双副本就绪、备用不采集、Node/Event 基线、Node label Diff、Event count 3→10/delta=7、Lease 换主、基线重建，以及切主后 Node Diff 和 Event count 10→12/delta=2。

E2E 结果保存在 `artifacts/e2e/run.JOg0f8Gn/result.json`，测试集群已清理；未访问用户集群或推送镜像。复现命令见 [开发指南](<development.md>)。GitHub 工作流尚未实际运行。

## 未验收范围

- 日志 Agent 与下游持久化链路。
- 固定 4 CPU/4 GiB 下的持续负载、突发与恢复能力。
- 大对象、热点/高基数、复杂 CEL 和限速出口下的容量。
- RSS/GC/CPU、延迟分位数、队列峰值及接受/输出/丢弃速率。

`make benchmark` 仅为合成回放，不包含真实 API 网络成本，也不证明输出持久化。不得据此宣称达到 [需求基线](<design/01-requirements.md>) 中的容量目标。
