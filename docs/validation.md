# 实施验证记录

## 环境与范围

2026-12-02 本地验证；Linux 5.15.0-203-generic / amd64，Intel i5-1235U，Go 1.27.4。Go 模块要求 1.26；Kubernetes api/apimachinery/client-go 一致锁定 v0.36.4。当前目录无 Git 元数据，因此无提交号。依赖校验和保存在 go.sum。未确定最低 Kubernetes 服务端版本，不将 HTTP fixture 当成真实集群兼容性认证。

## 可复现正确性检查

```sh
go test ./...
CGO_ENABLED=1 go test -race ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o bin/kube-state-logger ./cmd/kube-state-logger
./bin/kube-state-logger -check-config -config configs/default.yaml
```

已通过普通测试、race、vet、默认配置校验及静态二进制构建。`kubectl create --dry-run=client --validate=false -f deploy/kubernetes.yaml -o name` 已通过本地清单解码（非服务端校验，未创建资源）。主要覆盖投影去噪/集合/精确数量、稳定 Diff、CEL OR/错误/并发 activation、LRU 计数、双格式有界编码、阻塞出口、入口背压和 UID 顺序。真实 HTTP transport fixture 验证分页集合 RV、Bookmark/EOF 续接、410 gap/relist；Lease HTTP fixture 验证备用不采集、关闭选主零 Lease 请求、续租 403 失主停止双流和阻塞排空（父 context 仍未取消）。Lease fixture 显式使用 JSON，生产客户端保留 client-go 默认协商。

容器构建尝试：`docker build -t kube-state-logger:local .`。未完成：gcr.io/distroless/static-debian12:nonroot 拉取 metadata 时 TCP 443 超时；不是构建成功，也未推送或部署镜像。需在能访问基础镜像的环境重跑。

## 合成通知回放（不是容量验收）

```sh
GOMAXPROCS=4 GOMEMLIMIT=3GiB go test ./internal/collector \
  -run '^$' -bench BenchmarkReplay -benchtime=100000x -count=1 -benchmem
GOMAXPROCS=4 GOMEMLIMIT=3GiB KSL_REPLAY_DELAY=1ms go test ./internal/collector \
  -run '^$' -bench BenchmarkReplay -benchtime=20000x -count=1 -benchmem
# 可另跑，不与 race/容量统计混用：
GOMAXPROCS=4 go test ./internal/collector -run '^$' -bench BenchmarkReplay \
  -benchtime=100000x -cpuprofile=cpu.out -memprofile=heap.out
go tool pprof cpu.out
```

数据为确定性递增序列，无随机 seed：20,000 Node 初始投影，120,000 Event UID 循环，每 10 个 Event 插入一个 Node 更新；Event 使用短固定 note、Pod reference、series count，1% reason=Rare；Node 包含少量 labels/annotations，更新含 unschedulable。经过实际入口、固定 worker、投影/CEL/LRU、序列化和输出队列。不是均速 500/5,000 QPS 发生器，不模拟 API 解码或网络；不会伪造客户端事件发生时间。拒绝模式 Event 约拒绝 99%，Node 按 unschedulable 筛选；重复候选抑制后的实际输出比例不同。

| sink / 候选过滤 | Event 输入处理速率 | ns/op | B/op | allocs/op | 结束时 Go HeapAlloc |
|---|---:|---:|---:|---:|---:|
| io.Discard / 全通过 | 105,655/s | 9,465 | 9,104 | 157 | 169,103,752 B |
| io.Discard / 约99%拒绝 | 193,072/s | 5,179 | 4,925 | 75 | 163,352,160 B |
| 每 Write 延迟1ms / 全通过 | 98,245/s | 10,179 | 9,355 | 165 | 112,533,592 B |
| 每 Write 延迟1ms / 约99%拒绝 | 215,727/s | 4,636 | 5,040 | 80 | 77,526,472 B |

**解释限制**：速率包含输入处理等待，不含计时结束后的出口排空。慢 sink 场景允许输出队列丢新日志，高输入速率不表示高输出吞吐。HeapAlloc 是单点、不是峰值/RSS；GOMAXPROCS=4 不是 4 CPU cgroup，GOMEMLIMIT 不是 4GiB 内存硬限制。上表仅为短回放可运行性和量级参考，不能宣称容量目标达成，也未统计该次回放的输出丢弃数量、延迟分位数或对象编码尺寸分布。

## 尚未验收

- 真实 API Server 的 List/Watch/Lease 和日志 Agent 端到端冒烟；本次未访问用户集群。
- 固定 4 CPU/4GiB cgroup 下至少30分钟持续负载、20,000 Event/s 持续60秒及10分钟恢复窗口。
- 长 message / annotations 尺寸分布、热点/高基数、集合 CEL、多表达式列表、真实限速 pipe 与 Agent 对照。
- 容量报告所需 RSS/GC/CPU、p50/p95/p99、队列峰值、接受/输出/丢弃精确速率及恢复时间。

以上项按设计验收计划继续执行；未通过前不得以允许出口丢弃掩盖处理端持续落后。
