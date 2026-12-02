# 运行、部署与可观测性

## 构建与启动

使用 Go 1.26 和 [默认配置](<../configs/default.yaml>)：

```sh
go build -o bin/kube-state-logger ./cmd/kube-state-logger
./bin/kube-state-logger -config configs/default.yaml -check-config
# 本地：复制配置设置 kubeconfig 为文件路径，并按需要关闭选主。
./bin/kube-state-logger -config /path/to/local.yaml
```

配置启动时严格加载；未知字段、无效 CEL 等拒绝启动。运行时不重载。HTTP 默认为 :8080；应通过 NetworkPolicy/网络边界限制访问，接口没有内建认证/TLS。独立 `/metrics`、`/livez`、`/readyz` 不经过 stdout/stderr 队列；standby ready 不代表基线完成，API 故障和出口堵塞不令 liveness 失败。

## Kubernetes 部署

[容器构建文件](<../Dockerfile>) 使用非 root distroless 运行静态二进制。[清单](<../deploy/kubernetes.yaml>) 默认 kube-system，两个副本，独立 Lease Role；权限仅 Nodes 与 events.k8s.io Events 的 list/watch，以及 namespace 内 Lease get/create/update。不开启 core/v1 Event 回退，不授予 Node/Event 写权限。

```sh
docker build -t registry.example.com/observability/kube-state-logger:VERSION .
docker push registry.example.com/observability/kube-state-logger:VERSION
kubectl -n kube-system create configmap kube-state-logger \
  --from-file=config.yaml=configs/default.yaml --dry-run=client -o yaml | kubectl apply -f -
# 先将清单中的 kube-state-logger:local 替换为上方已推送镜像（生产固定 digest）。
kubectl apply -f deploy/kubernetes.yaml
kubectl -n kube-system rollout status deploy/kube-state-logger
kubectl -n kube-system get lease kube-state-logger -o yaml
kubectl -n kube-system logs -l app=kube-state-logger --all-containers --prefix --tail=30
```

ConfigMap 必须先创建；避免复制默认配置导致两个来源漂移。修改 namespace 时需同步 ServiceAccount、Role/Binding、Deployment、Service 和配置内 `leaderElection.namespace`。关闭选主时设 replicas=1，并移除 Lease Role/RoleBinding；多个副本会重复输出。requests 1 CPU/1Gi、limits 4 CPU/4Gi、GOMEMLIMIT=3GiB 只是初始资源预算，非容量保证。Node 基线随对象数/投影尺寸增长；入口解码、大对象和临时分配也需计量。

## 日志与来源注入

stdout 的业务及内部标记使用配置的 json/txt；stderr 普通诊断同格式、异步且限频。容器 CRI 日志采集器须保留 stream、Pod UID、namespace、节点及镜像版本。应用不携带 cluster/schemaVersion/sessionID，必须在外部增加集群来源。例如 Fluent Bit 在已有 Kubernetes 元数据 filter 后追加：

```ini
[FILTER]
    Name    modify
    Match   kube.*
    Add     cluster production-eu-1
```

该示例只说明静态来源注入，不提供完整采集器安装；按实际 tag 调整 Match，先验证 JSON 解包与字段冲突策略。txt 中复合字段仍为紧凑 JSON，不要按空格简单切分。Pod 重建时计数归零；Prometheus 和日志以 Pod/instance 区分，不能跨进程直接视为累计连续。

默认 labels/annotations 全量进入 Node 投影；敏感 key 不会自动脱敏。可排除整个投影字段，或在受信任下游脱敏；CEL 不是转换器。避免将对象 UID/name、消息、表达式原文作为指标标签。

## 监控与初始告警

Prometheus 抓取每个 Pod 的 8080 `/metrics`，不要只通过负载均衡 Service 抓到随机副本；可按既有平台配置 PodMonitor 或注解发现。每个实例有独立 registry，含 Go/process 指标。核心指标前缀 `kube_state_logger_`，标签只有有限 flow/reason/stage。

以下表达式是初始建议，窗口/阈值需按实际集群调优；先按 job、namespace 限定本部署：

```promql
# 出口存在已知丢弃或 writer 故障
sum by (flow, reason) (rate(kube_state_logger_output_dropped_total[5m])) > 0
sum by (flow) (rate(kube_state_logger_writer_errors_total[5m])) > 0
# 所有启用选主副本中无 leader（关闭选主时不使用此规则）
sum(kube_state_logger_leader) != 1
# 活跃副本流不可用；standby 不应被当成故障
(kube_state_logger_stream_available == 0)
  and on (instance) (kube_state_logger_collecting == 1)
# 连续性失效或日志超大
sum by (flow, reason) (increase(kube_state_logger_gaps_total[10m])) > 0
sum by (flow) (increase(kube_state_logger_oversize_total[10m])) > 0
# 内部摘要和诊断也可能被丢弃
sum(rate(kube_state_logger_internal_dropped_total[5m])) > 0
sum(rate(kube_state_logger_diagnostic_dropped_total[5m])) > 0
# 资源接近限制（同时监控容器cgroup RSS/OOM）
process_resident_memory_bytes > 3.5 * 1024 * 1024 * 1024
```

对无 leader 建议持续 1 分钟后报警，流不可用持续 5 分钟后报警。额外配置抓取目标 absent/up=0，才能发现整个部署退出。观察 queue_records/queue_bytes、received/processed、event_cache_entries/bytes/evictions、baseline_ready 和 last_received/processed_timestamp_seconds。静默集群没有更新不意味着异常；不可单凭最后接收时间判定断流。内部 loss 只统计进程已知输出丢弃，gap 不能推算准确未观察数量。内部标记也可能丢失，指标作为独立证据。

## 停止、切主与升级

SIGTERM 或失去 Lease 后停止入口，处理已接受任务，尽力排空，然后退出；不在同一进程重新选主。stdout 是不可取消的 io.Writer，阻塞时排空可能无限等待；SIGTERM 最终由 kubelet 45 秒宽限期强杀，尾行可能残缺。仅失去 Lease 不会开始 Pod 终止计时，需要运维显式终止卡住旧实例。不要让 liveness 因背压自动重启来掩盖丢失。

默认 RollingUpdate **不保证先更新 standby**，也不保证异配置副本不产生混合语义。严格交接使用以下受控流程：

1. 从 Lease holderIdentity 的 hostname 前缀和 Pod 名确认 leader（identity 为 hostname_随机UUID，不是 Pod UID），记录配置/镜像版本、基线与队列指标。
2. 使用 `OnDelete` 管理策略不适用于 Deployment；不要假设删 standby 后 Deployment 会采用尚未发布的新模板。需要精确控制时，建立独立的单副本新版本 Deployment（共享同一 Lease、ServiceAccount，使用不重叠 selector），保持旧 leader 运行。
3. 等新实例 ready 且确认未发起业务采集后，停止旧部署（将旧 Deployment 缩容 0），等待退出；旧 stdout 阻塞时按运维策略终止并承认尾部丢失风险。新实例接管后确认 baseline_ready、双路可用及 gap 标记。
4. 将新部署扩为两个副本并删除旧部署。交接窗口仍可能乱序/重复，不具备 fencing 或 exactly-once。

如果接受受控停机，可直接旧部署缩容 0、修改镜像和 ConfigMap、再扩容 2；输出有明确采集缺口。配置修改必须同步所有候选副本，避免长期混合语义。

## 验证边界

本仓库单元测试覆盖有界出口、阻塞 writer、双格式编码与大小边界，不能证明真实集群容量。应分开执行投影基准、合成回放和真实 API Server/日志 Agent 端到端测试；记录版本、CPU/内存限制、seed、对象尺寸分布、CEL 接受率、输出吞吐、丢失和 gap。20,000 Nodes、5,000 Event/s、20,000/s 突发均为目标，未经报告不得宣称达标。
