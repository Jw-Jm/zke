# 容器监控指标覆盖

本文是 YCE 容器监控与腾讯云[《容器监控图表指标》](https://cloud.tencent.com/document/product/248/105374)
的逐分类验收基线。参考页最近更新时间为
2025-07-18；本次核对共 27 个分类、465 个图表行、236 个原始或预聚合指标名。

“覆盖”表示图表回答的问题、作用域和单位已在 YCE 中实现，不要求复制腾讯云的 Dashboard 布局或
云厂商私有记录规则。同一信号在参考页中经常以不同聚合维度重复出现，YCE 使用一个采集信号和多个
具名查询按 Cluster、Namespace、工作负载类型、工作负载、Pod、容器、节点或 GPU 维度展示。
当前 Console 将 394 个可绘图查询组织为 59 个视图、276 个图表；其余两个目录查询用于集群清单和
采集健康判定。相关曲线使用相同单位时合并到一张图，因此图表数不与参考页的重复行数一一相等。

## 逐分类矩阵

| 参考分类 | 图表行 | YCE 入口 | 实现方式 |
| --- | ---: | --- | --- |
| 集群监控概览 | 28 | 集群总览、资源监控 | 集群容量、申请、限制、利用率、对象健康和 Top N |
| 集群 Namespace 大盘 | 38 | 集群总览 → Namespace 资源大盘、资源监控 → Namespace | 用量、申请、限制、配额、对象规模、PVC 申请量 |
| API Server（独立集群） | 15 | 核心组件 → API Server | 可用率、读写 SLI、队列、延迟、资源 |
| Controller Manager（独立集群） | 9 | 核心组件 → Controller Manager | 健康、队列、API 请求、延迟、资源 |
| Scheduler（独立集群） | 6 | 核心组件 → Scheduler | 健康、API 请求、调度队列、尝试次数、资源 |
| Kubelet | 24 | 核心组件 → Kubelet | 运行对象、运行时、Pod Worker、存储、Cgroup、PLEG、资源 |
| Proxy | 12 | 核心组件 → Proxy | 健康、规则同步、网络编程、API 请求、资源 |
| 集群节点监控详情 | 23 | 资源监控 → 节点、网络监控、存储监控 | 资源、负载、磁盘、文件系统、网络、Socket、系统状态 |
| 节点 Pod 监控 | 8 | 资源监控 → 节点 Pod 密度、应用监控 → Pod | Pod 数量、申请、用量、限制及对象明细 |
| 工作负载监控概览 | 4 | 应用监控 → 工作负载资源 | CPU/内存用量、申请与限制 |
| Deployment | 26 | 应用监控 → Deployment | 生命周期、副本、CPU、内存、网络、Socket、文件系统 |
| StatefulSet | 25 | 应用监控 → StatefulSet | Generation、生命周期、副本、CPU、内存、网络、Socket、文件系统 |
| DaemonSet | 4 | 应用监控 → DaemonSet | 副本、CPU、内存、网络与文件系统；覆盖参考页并提供额外诊断图 |
| 集群 Pod 监控 | 29 | 应用监控 → Pod 资源、资源监控 → Pod/容器 | 生命周期、重启、资源、内存明细、限流、网络、文件系统、进程与 Socket |
| CoreDNS | 22 | 核心组件 → CoreDNS | 资源、请求维度、响应码、报文大小、延迟、上游、缓存 |
| 集群网络监控 | 13 | 网络监控 → 集群网络、节点网络 | 带宽、包、丢包、TCP 重传和 Socket |
| 命名空间 Pods 网络监控 | 9 | 网络监控 → Namespace Pods 网络 | Namespace 带宽、包和丢包；可继续按 Pod 下钻 |
| 命名空间工作负载网络监控 | 11 | 网络监控 → 工作负载网络 | Namespace 过滤后按工作负载归并 |
| Pod 网络监控 | 8 | 网络监控 → Pod 网络 | 带宽、包、错误与丢包 |
| 工作负载网络监控 | 11 | 网络监控 → 工作负载网络 | 带宽、包、错误与丢包，保留工作负载类型 |
| PVC 存储监控 | 4 | 存储监控 → 持久卷 | 空间和 inode 的已用、容量与利用率 |
| Controller Manager（托管集群） | 10 | 核心组件 → Controller Manager | 使用标准进程/cAdvisor 指标等价实现；端点不可见时明确无数据 |
| Scheduler（托管集群） | 9 | 核心组件 → Scheduler | 使用标准进程/调度器指标等价实现；端点不可见时明确无数据 |
| API Server（托管集群） | 23 | 核心组件 → API Server | 使用标准 API Server 指标等价实现；端点不可见时明确无数据 |
| GPU Cluster | 8 | GPU 监控 → GPU Cluster | 设备数、利用率和显存汇总 |
| GPU Node | 44 | GPU 监控 → GPU Node、GPU 设备明细 | 节点汇总和 DCGM 设备级引擎、链路、时钟、能耗、温度、错误与限制 |
| GPU Pod | 42 | GPU 监控 → GPU Pod、GPU 设备明细 | Pod 资源与 GPU 设备指标，保留 Namespace、Pod 和设备身份 |

## 指标兼容与采集边界

- 腾讯云文档中的 `cluster` 标签由 YCE Server 根据 Agent 连接身份强制写为 `yce_cluster_id`；客户端
  不能覆盖。图表的“查看查询语句”展示可移植 MetricsQL，省略该内部标签，实际执行仍强制注入。
- `*_cpu_cores`、`*_memory_bytes` 等旧版 kube-state-metrics 指标使用当前通用的
  `kube_pod_container_resource_requests|limits{resource="cpu|memory"}` 等价实现。
- 腾讯云的 `node_namespace_pod_container:*`、`namespace_workload_pod:*`、`pod_core_usage`、
  `pod_mem_usage` 等云厂商记录规则不要求集群安装；YCE 由 MetricsQL 在查询时从标准指标和 Pod owner
  关系归并。
- kube-state-metrics 采集节点、Pod、工作负载、Job/CronJob、Service、Ingress 和存储对象的状态与
  生命周期指标。Secret 和 ConfigMap 不授予常驻采集器全集读取权限；它们的当前对象信息只能通过
  用户请求时的 Kubernetes 资源 API 和 RBAC 查看，不形成后台时间序列。这是安全边界，不计入采集器
  的“已覆盖”声明。
- 托管 Kubernetes 可能不向租户暴露控制面 `/metrics`。YCE 不绕过云厂商网络和权限边界；端点不可达
  时图表明确显示无数据，其他监控不受影响。
- GPU 指标自动发现集群中已有的 NVIDIA DCGM Exporter。YCE 不在没有明确授权的集群中自动安装 GPU
  工作负载。
- DCGM Exporter 的 `DCGM_FI_DEV_FB_*` 与 `DCGM_FI_DEV_BAR1_*` 以 MiB 上报，Server 在设备级查询和
  Cluster、Node、Pod 汇总查询中统一换算为 bytes 后再返回。
- GPU 抓取把导出器自身的 Namespace 和 Pod 记录为 `exporter_namespace`、`exporter_pod`，不占用
  `namespace`、`pod`。业务 Pod 的归属只来自 DCGM 指标自带的 `namespace`、`pod` 标签；Pod 图表忽略
  没有业务绑定的设备，这类设备仍出现在设备、Node 和 Cluster 视图中。导出器标签不会覆盖工作负载，
  Server 也不整体信任 `exported_*` 标签。
- 重新安装采集组件才会更新抓取配置；Server 不静默改写集群中已经运行的采集配置。重装会重写 ConfigMap，
  运行中的 vmagent 以 30 秒的检查间隔重新读取挂载目录，投影卷同步通常在一分钟内完成，无需人工 `/-/reload`
  或删除 Pod；新配置无法解析时保留上一份有效配置继续抓取。已有采集器重装后，GPU Pod 归属修复对后续采样
  生效，历史序列不会自动改写。
- 抓取配置包含 `scrape_align_interval: 250ms`，用于限制 `scrape_interval` 切换触发的抓取循环重调度间隔；
  既有安装需重装采集组件获得该设置；kubelet 三个端点也不使用 `honor_timestamps`，避免重载失效标记复用旧显式
  时间戳，需同样重装生效。Server 侧对重载瞬时的失效标记有界暂存，仅在事件时间替代窗口内由真实样本取代，详见
  [可观测性平台 §5.3](../architecture/observability-phase-3.md#53-三个采集组件) 与
  [可观测性平台](observability.md)。

## 验收要求

- 每个具名查询生成的执行表达式必须能被 MetricsQL 解析。
- 每个图表响应必须同时返回不含 `yce_cluster_id` 的可移植表达式；Console 支持查看和复制。
- Console 中使用的查询名必须存在于 Server 目录；目录查询、采集 allowlist 和文档不得相互漂移。
- 需要真实端点的控制面、CoreDNS 和 GPU 图表必须在无端点时明确说明依赖，不把无数据伪装成零。

## 指标回归门禁（第 11 项）

指标目录不再只靠“能解析”的单元测试。真实 VictoriaMetrics 上的目录测试是发布门禁的一部分，入口只有一个：

```bash
YCE_TEST_DOCKER_CONTEXT=orbstack make test-metrics-catalogue
# 或：DOCKER_CONTEXT=orbstack make test-metrics-catalogue
```

该目标启动一个专用、空白、短期的 VictoriaMetrics v1.149.0 容器，只发布随机回环端口，就绪等待有超时，
成功、失败和中断路径都会删除容器与本次创建的唯一临时目录，不清理其他任务的临时文件；
`YCE_TEST_METRICS_STORAGE_URL` 已设置时直接拒绝运行，避免误连真实存储。
随后以 `-count=1` 运行 `pkg/server/metricsquery` 与 `pkg/agent` 的验收用例及契约用例，包括
`TestCatalogueCoverageContract`、`TestRenderedScrapeConfigProducesDeclaredFamilies` 与
`TestCoverageContractRejectsIncompleteDeclarations`，并用 `hack/check-go-test-report.py` 读取
`go test -json`。门禁先从目录生成完整子用例清单，逐项核对每个具名查询及支持 Namespace 的过滤分支确实
执行并通过：指定用例未找到、未执行、被跳过、0 项、任一目录或 Namespace 子用例缺失、存储不可达或断言
失败都会返回非零；报告列出期望/通过/失败/跳过/未执行数量、子用例计数、缺失子用例和失败项。

普通 `make test` 仍是快速单元测试，存储不可用时相关用例跳过；第 11 项验收不允许跳过，CI 的
`metrics-catalogue` job 运行上述 Make 入口，`release` 通过 `needs` 依赖它，PR、push 和发布都无法绕过。
门禁自身可用 `make test-metrics-catalogue-selftest` 验证：每个变异使用干净隔离的临时副本，必须命中目标
文本并出现对应断言失败，不能用编译或网络等无关错误冒充阻断；覆盖缺采集规则、缺查询、缺样本、缺预期、
字段缺失或 null 的预期值、错误单位或数值、跳过、未匹配、子用例缺失/跳过/失败、存储不可达，以及通过真实
门禁路径启动失败（使用已有锁定镜像，检查原容器名被清理）。中断用例会等待 GPU relabel 测试的真实 vmagent
容器启动并核对挂载来自本次 TMPDIR 后再打断，验证存储与 vmagent 两个容器、报告目录与 Go 测试临时目录均已
清理，且同目录其他任务文件保留；外层门禁按本次运行唯一标识精确兜底清理，不按宽泛前缀清理并行任务。

### 新增指标必须同步声明

每一项新增指标或新增具名查询都必须同时补齐以下四类信息，缺一即失败：

1. **生产采集来源**：指标族、生成配置中的 `job_name`、实际允许/过滤规则和关键标签归属。
   声明位置是 `pkg/shared/metriccontract/sources.json`；Agent 测试会渲染生产抓取配置并核对
   允许列表、kube-state 原因过滤和 job 是否存在，Server 测试会确认表达式读取的族与声明一致。
2. **具名查询、表达式和单位**：目录中的 `Definition`、其 `Unit`、`Dimensions` 和可选的 Namespace /
   Top 分支；表达式解析出的指标族和 `job` 选择必须与声明相同。
3. **独立合成时序**：在 `pkg/server/metricsquery` 的种子辅助函数中写入该族真实形状的样本，
   包括必要的 join 关联、计数器递增、直方图桶与 `+Inf`、跨 Namespace 同名对象和 GPU 设备身份；
   不能只在期望文件里写结论。
4. **独立预期值**：在 `pkg/server/metricsquery/testdata/catalog_expectations.json` 中按查询名声明
   预期序列的关键标签、数值、单位和容差。预期值来自种子样本的含义，不从被测表达式或实际返回值反推；
   复用已有指标族的新查询也必须有自己的条目，不能借用其他查询的“非空”结论。每条预期序列必须显式写出
   `value`，字段缺失或为 `null` 不会按 `0` 通过；真实期望为 `0` 时必须显式写 `"value": 0`。

可复用的新增范例（以 node-exporter 的 `node_memory_AnonHugePages_bytes` 为例）：

1. 在 `sources.json` 增加 `"node_memory_AnonHugePages_bytes": {"jobs": ["node-exporter"]}`；
2. 在 `catalog.go` 增加 `Definition`，例如 `Name: "node_hugepage_usage"`、`Unit: UnitBytes`、
   `Dimensions: []string{"node"}`、表达式按 `yce_cluster_id` 过滤并保留 `node`；
3. 在 `seedNodeSamples` 中为该族写入固定值（例如 256 MiB）和 `node="probe-node"`；
4. 在 `catalog_expectations.json` 增加对应查询：`families`、`sources`、`unit`、一条
   `node="probe-node"` 的预期序列和 `268435456` 的数值；
5. 运行 `make test-metrics-catalogue` 与 `make test-metrics-catalogue-selftest`。

门禁不证明真实 GPU 硬件或第三方导出器版本的行为。GPU 的采集侧证据来自生产 relabel 配置经 vmagent
抓取合成 `/metrics`：同名 Pod 跨 Namespace 保留、未绑定设备不被归入 Pod、`exporter_namespace` /
`exporter_pod` 与业务 `namespace` / `pod` 不互相覆盖；真实设备仍需在具备授权的 GPU 集群单独验收。
