# kube-state-logger

通过 Kubernetes List/Watch 将 Node 状态变化与 `events.k8s.io/v1` Events 转为 JSON Lines 或单行 txt。只观察状态，不是 Kubernetes Audit Logs：不提供操作者，不保证观察到每次中间修改。

## 快速开始

需要 Go 1.26；集群须提供 Nodes、`events.k8s.io/v1`，启用选主还需 Lease API。尚未验证具体 Kubernetes 最低版本及目标容量。

```sh
make build
make config-check
make ci    # 与 GitHub CI 使用同一入口
make e2e   # Docker + kind 真实集群冒烟
```

[默认配置](<configs/default.yaml>) 使用 in-cluster 凭证；本地运行请复制配置并填写 `kubeconfig`。配置严格校验，CEL 先编译后启动 HTTP/选主；修改配置后需重启。部署命令、权限、指标和升级见 [运维说明](<docs/operations.md>)；完整 [部署清单](<deploy/kubernetes.yaml>) 与 [容器构建](<Dockerfile>) 已提供。

构建目标、GitHub Actions、Dependabot 和 E2E 使用说明见 [开发指南](<docs/development.md>)；许可证为 [Apache-2.0](<LICENSE>)。

## 语义与边界

- 默认 Lease 主备，仅 leader 采集；standby 可 ready。关闭选主后每副本独立采集，建议单副本。
- Node 默认只建初始基线；随后输出 add/diff/delete，update 不附完整 old/new。Event 初始 List 默认只建基线；首次观察和缓存 miss 的 delta=null，不把累计 count 当新增次数。
- `node.cels` / `event.cels` 条目 OR，支持单条 `&&`；过滤只影响输出，不影响基线和计数。
- stdout 为业务与内部标记，stderr 为独立有界诊断；json/txt 均单行、稳定排序，按最终字节（含换行）限制大小。
- Node/Event 输出配额独立，默认按记录数 4:1 单 writer 调度；满时丢新记录，基线继续推进。loss/gap/oversize 标记尽力而为，不保证持久化。
- 默认收集全部 labels/annotations，可能包含敏感信息；可用 fields 排除整个字段，不支持 key 级脱敏。
- 无 WAL、ACK、跨重启补偿；stdout 成功不等于下游落盘。日志没有 cluster/sessionID，来源应由采集链路注入。
- 无应用内排空超时；阻塞 stdout 可能使退出无限等待。SIGTERM 由 Pod 45 秒宽限期兜底；仅失主不会自动获得终止期限。

## 验证与验收

实际命令、短合成回放结果及未验收项见 [验证记录](<docs/validation.md>)。

单元/合成测试不能代替真实 API Server、Lease 故障切换及日志 Agent 端到端验证。20,000 Node、5,000 Event/s 等均为待验证目标，不是已达成容量保证。
