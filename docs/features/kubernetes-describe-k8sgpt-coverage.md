# Kubernetes Describe 与 K8sGPT Analyzer 诊断覆盖对照

本文对照 K8sGPT Analyzer 与 ZKE `pkg/server/kubernetesdescribe` 的现有诊断规则，按资源类型给出
“已覆盖 / 可复用 / 需新增 / 不适用”清单，并说明每条规则所需的数据、现有缓存能否满足以及实际缺口。

目的是避免重复开发已有能力，并把“值得补的规则”和“ZKE 有意不做的规则”区分开。

## 1. 结论摘要

- ZKE 的 describe 规则集中在**状态型故障**：Pod 未能调度、镜像拉取、容器配置、反复重启、异常退出、
  OOM、挂载失败、探针失败；Node Condition 与容量水位；工作负载 Condition 与创建被拒；Service、Ingress、
  Gateway API 的控制器状态与后端引用；HPA/VPA/KEDA；PVC；ResourceQuota/PDB。
- 在 Pod、Service、Ingress、Gateway、HPA、PDB、PVC 上，ZKE 与 K8sGPT 等价或更强；Node 的标准
  Condition 等价，但 EKS/AKS/node-problem-detector 扩展 Condition 尚未覆盖。ZKE 独有 VPA/KEDA、
  Gateway Listener、Ingress 端口/端点、Node 容量水位、HPA generation 陈旧等规则。
- 主要缺口是 K8sGPT 的**静态引用完整性 / 配置审计**类规则：ConfigMap、Security（RBAC、默认
  ServiceAccount、privileged）、Validating/MutatingWebhookConfiguration、StorageClass/PersistentVolume、
  Ingress/Gateway 的类与引用存在性、HPA 目标与资源配置。
- **现有缓存不是这些规则的答案**：describe 全程实时读取对象与 Event；Agent 资源缓存只保存 10 类核心资源的
  摘要和 9 类扩展资源的裁剪对象，缺少 Conditions、容器状态、Events、EndpointSlice、ConfigMap、RBAC、
  Webhook、DRA 与 Karpenter 数据。
- K8sGPT 版本差异必须写清：已安装的 0.4.36 没有 `ResourceClaim`、`NodeClaim`、`NodePool`、
  `ValidatingAdmissionPolicy`；这些只在 K8sGPT main 中存在。0.4.36 还会把 `kube-root-ca.crt` 误报为
  未使用 ConfigMap，main 已修复。

## 2. 对照基准与确定性对跑

### 2.1 对照对象

| 一侧 | 版本 / 位置 |
| --- | --- |
| ZKE | 本仓库 `pkg/server/kubernetesdescribe`（commit `6611223`） |
| K8sGPT（已安装） | `/opt/homebrew/bin/k8sgpt` 0.4.36，2026-07-10 构建 |
| K8sGPT（规则参考） | `k8sgpt-ai/k8sgpt` main 分支 `pkg/analyzer/` |

K8sGPT 0.4.36 的 Analyzer 分为两组：

- 默认启用：Pod、DaemonSet、Deployment、ReplicaSet、Service、StatefulSet、Node、
  ValidatingWebhookConfiguration、PersistentVolumeClaim、Ingress、Job、CronJob、
  MutatingWebhookConfiguration、ConfigMap。
- 需显式 `--filter` 启用：GatewayClass、Gateway、HTTPRoute、Storage、NetworkPolicy、
  PodDisruptionBudget、HorizontalPodAutoscaler、Security，以及 OLM 系列与 Log。

main 额外增加：ValidatingAdmissionPolicy、ResourceClaim、NodeClaim、NodePool。

### 2.2 对跑方法

关闭 `--explain`，只取确定性结果与 JSON 输出；在测试集群 `orbstack` 上执行：

```bash
k8sgpt analyze --kubecontext orbstack --no-cache --output json
k8sgpt analyze --kubecontext orbstack --no-cache --output json \
  --filter Security,Storage,HorizontalPodAutoscaler,PodDisruptionBudget,NetworkPolicy,ValidatingWebhookConfiguration,MutatingWebhookConfiguration
```

实测结果：

- 默认 Analyzer 报告 8 条 ConfigMap 问题：5 条是 `kube-root-ca.crt`，3 条是 kube-system 内部
  ConfigMap（`cluster-dns`、`extension-apiserver-authentication`、
  `kube-apiserver-legacy-service-account-token-tracking`）。这验证了 0.4.36 缺少
  `isRootCAConfigMap` 排除，属于版本缺陷而非 ZKE 缺口。
- 扩展 Analyzer 报告 1 条 `Security/ServiceAccount`：`zke-system` 的 `default` ServiceAccount 被
  PostgreSQL、Server、VictoriaMetrics 三个 Pod 使用。ZKE 没有对应规则。
- 其余扩展 Analyzer 在该测试集群没有可报告的故障，说明它们主要覆盖配置审计，而不是当前负载的
  运行故障。

### 2.3 未验证项

ZKE Server 虽然运行在 `orbstack` 的 `zke-system`，但登录需要首次运行页设置的管理员口令，当前会话没有
凭据，因此**没有对同一个集群执行 ZKE describe 的在线对跑**。ZKE 侧结论来自源码逐条核对与现有单测：

```bash
go test ./pkg/server/kubernetesdescribe/...
# ok github.com/togettoyou/zke/pkg/server/kubernetesdescribe (cached)
```

要完成真正的逐条对跑，需要先用管理员会话调用 `POST /api/v1/auth/login`，再对同一 Namespace 下的对象调用
describe 接口；这一步不影响本文的覆盖判定，但应在补充规则后作为回归手段执行。

## 3. 数据与缓存现状

### 3.1 describe 的读取路径

- 对象：`ResourceAccess` → `kubernetesresource.ListResources` / `GetResource` →
  Agent `RequestResource`，`RESOURCE_REPRESENTATION_FULL_OBJECT`，即实时读 Kubernetes API。
- Event：`resourcewatch` 快照模式，按对象 UID 精确过滤，默认 50 条。
- describe 不读取 Agent 资源缓存，也不通过缓存回答任何 finding。

### 3.2 Agent 资源缓存覆盖

`pkg/agent/resourcecache` 维护一个只读模型，只能回答两类查询：`OVERVIEW_SNAPSHOT` 与 `SUMMARY_LIST`。

| 缓存分组 | 资源 | 形态 | 能否支撑 finding |
| --- | --- | --- | --- |
| CoreResources | Node、Namespace、Pod、Deployment、StatefulSet、DaemonSet、Job、CronJob、PV、PVC | 命名摘要 | 否：无 Conditions、容器状态、Event；PVC 仅 phase 可用 |
| ExtendedResources | Service、Ingress、StorageClass、HPA、PDB、NetworkPolicy、ResourceQuota、LimitRange、PriorityClass | 裁剪对象（删 `managedFields` 与 `annotations`） | 部分：spec/status 在，但默认 StorageClass 依赖的注解被删除；无 EndpointSlice |
| 明确不缓存 | ConfigMap、Secret、RBAC、Webhook、ValidatingAdmissionPolicy、ResourceClaim、DeviceClass、NodeClaim、NodePool、EndpointSlice、ReplicaSet、Event、Gateway API、VPA、KEDA | — | 否 |

结论：缓存是为概览与列表服务的读模型，不是诊断数据源。新增规则应复用实时读取，不应为 describe 扩展缓存。

### 3.3 新增规则可用的读取边界

- `ListResources` / `GetResource` 接受任意被 Agent discovery 到的主资源 GVR，支持集群级对象（Namespace 为空）。
- 通用路径拒绝 `secrets` 与 `events`；Secret 只能走专用 API，Event 只能走 Event 流。
- 集群级对象的 Event 读取返回 `unsupported_scope`；Node 是唯一例外。
- 实际能否读某类资源，还受 Agent ServiceAccount 的 RBAC 限制；RBAC/ConfigMap 等已被 Server 其他功能读取，
  通常可直接复用。

## 4. 判定口径

| 判定 | 含义 |
| --- | --- |
| 已覆盖 | ZKE 已有等价或更强的 finding，无需重复实现 |
| 可复用 | 规则尚未实现，但现有数据类型与读取路径已能支撑，只需补规则和小范围读取 |
| 需新增 | 需要新的数据类型、读取能力、产品入口或依赖，超出“补一条规则” |
| 不适用 | ZKE 有意不做，或与 Secret/日志/静态审计等产品边界冲突 |

## 5. 按资源类型的覆盖清单

### 5.1 Pod

K8sGPT 的 Pod Analyzer 读取 Pod 状态与 Event；ZKE 的 `podFindings` 读取 Condition、容器当前/上一次状态与
精确 UID Event，规则更细。

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| Pending + `PodScheduled=Unschedulable` | `PodUnschedulable` | 已覆盖 | Pod Condition + `FailedScheduling` Event | 否 | ZKE 用调度器 Event 补全 message |
| Pending + `SchedulingGated` | `PodUnschedulable`（reason 为 `SchedulingGated`） | 已覆盖 | Pod Condition | 否 | 不合成额外文本 |
| `Status.Reason=Evicted` | 无 | 可复用 | PodSummary.Phase/Reason/Message | 否 | 直接按 reason 生成即可 |
| ContainerCreating + `FailedMount` / `FailedCreatePodSandBox` | `VolumeMountFailure`（挂载类）；sandbox 无 | 可复用 | Pod Events | 否 | 补 `FailedCreatePodSandBox` |
| CrashLoopBackOff + LastTerminationState | `CrashLoopBackOff` | 已覆盖 | 容器状态 | 否 | 带 exit code 与上次 message |
| 探针杀死后的重启（exit 137/143 + Unhealthy） | `ProbeFailure` 仅 Running 未 Ready；CrashLoop 只带 exit code | 可复用 | LastState + `Unhealthy` Event | 否 | 补 liveness/startup 归因 |
| Waiting 错误原因集合 | `ImagePullFailure` / `ContainerConfigError` | 已覆盖（部分） | 容器 waiting reason | 否 | ZKE 缺 `PreCreateHookError`、`PreStartHookError`、`RunContainerError` |
| Terminated + 非零退出码 | `ContainerTerminated` / `OOMKilled` + `ExitCode` | 已覆盖 | 容器状态 | 否 | ZKE 区分 `OOMKilled`，强于 K8sGPT |
| Running 未 Ready + `Unhealthy` | `ProbeFailure` | 已覆盖 | Pod Condition + Event | 否 | |
| Init 容器失败 | 容器级 finding | 已覆盖 | 初始化容器状态 | 否 | ZKE 还覆盖 ephemeral 容器 |
| Pod 日志错误行 | 无 | 不适用 | Pod 日志正文 | 不缓存 | 日志是独立能力，describe 不做正文分析 |

### 5.2 Node

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| `Ready` 非 True | `NodeNotReady` | 已覆盖 | Node Conditions | 否 | |
| Memory/Disk/PID Pressure、NetworkUnavailable | 对应四个 finding | 已覆盖 | Node Conditions | 否 | |
| EKS/AKS/node-problem-detector 扩展 Condition | 无（未知类型忽略） | 可复用 | NodeDetail.Conditions（已全量） | 否 | 需补“已知健康状态”映射与未知条件策略 |
| `spec.unschedulable` | `NodeSchedulingDisabled` | 已覆盖 | Node detail | 否 | ZKE 独有 |
| requests / Pod 数达可分配量 90% | `NodeCPURequestsHigh` 等 | 已覆盖 | Node allocatable + 已分配 Pod requests | 部分 | ZKE 独有；缓存摘要有基础数值但 describe 未用 |
| `EtcdIsVoter` 跳过 | 未知类型忽略 | 已覆盖（等价） | — | — | 行为一致 |

### 5.3 Workload

ZKE 的工作负载规则刻意克制：工作负载只报告“控制器放弃推进、创建被拒、Job 失败”，副本不足的症状归因到
Pod。这与 K8sGPT 在 Deployment/StatefulSet/DaemonSet 上直接报副本数不一致，但诊断路径更强。

#### Deployment / ReplicaSet

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| spec 与 ready 副本不一致（带 stale/健康推进保护） | 无（有意不报） | 不适用 | Deployment status | 否 | 症状由 Pod finding 解释 |
| `Progressing=False` | `WorkloadProgressStalled` | 已覆盖 | 工作负载 Condition + Event | 否 | |
| ReplicaSet `ReplicaFailure`/`FailedCreate` | `ReplicaCreateRejected` | 已覆盖 | RS Condition + `FailedCreate` Event | 否 | ZKE 会读取 Deployment 下的 ReplicaSet Event |

#### StatefulSet

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| `spec.serviceName` 指向不存在的 Service | 无 | 可复用 | WorkloadDetail.ServiceName + Service 读取 | 否 | |
| volumeClaimTemplate 的 StorageClass 不存在 | 无 | 需新增 | 原始 STS spec + StorageClass | 否 | WorkloadDetail 不暴露 claim template 的 storageClassName |
| 序号 Pod 非 Running / 首个 Pod 缺失 + Event | Pod 聚合 + 工作负载 Condition | 可复用 | Pod 列表 + 工作负载 Event | 否 | StatefulSet 直接拥有 Pod，现有聚合可用 |

#### DaemonSet

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| `NumberReady < DesiredNumberScheduled` | 无（Pod 聚合可见） | 可复用 | WorkloadDetail.Replicas | 否 | 可补一条 DS 级计数规则 |
| ImagePullSecret 不存在 | 症状由 `ImagePullFailure` 覆盖 | 不适用 | Secret 存在性 | 不缓存 | 直接读 Secret 与 ZKE 的 Secret 边界冲突 |

#### Job / CronJob

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| Job `spec.suspend=true` | 无 | 可复用（需补字段/通用读取） | WorkloadDetail 未暴露 Job suspend | 否 | 暂停是显式配置，是否作为告警需产品确认 |
| Job `Failed` Condition 或 `Status.Failed>0` + 事件 | `WorkloadFailed` | 已覆盖（部分） | Job Condition + `BackoffLimitExceeded`/`DeadlineExceeded` Event | 否 | ZKE 缺“无 Failed Condition 但 Status.Failed>0”分支 |
| CronJob `spec.suspend=true` | 无 | 可复用 | WorkloadDetail.CronJob.Suspend | 否 | 同上，暂停是显式配置 |
| CronJob schedule 非法 | 无 | 需新增 | CronJob.Schedule | 否 | 需引入 cron 解析依赖 |
| `startingDeadlineSeconds` 为负 | 无 | 可复用 | WorkloadDetail.StartingDeadlineSeconds | 否 | |
| CronJob 的 Pod 检查 | 由 Job describe 接续 | 已覆盖 | — | — | ZKE 有意在 CronJob 停在 Job 层 |

### 5.4 Service

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| Endpoints 为空 | `ServiceNoEndpoints` | 已覆盖 | EndpointSlice | 否 | ZKE 使用 `discovery.k8s.io/v1`，不用已弃用 Endpoints |
| 存在 NotReady 地址 | `ServiceNoReadyEndpoints` | 已覆盖 | EndpointSlice | 否 | |
| Service 的任意 Warning Event | 无（只报 LoadBalancer pending） | 可复用 | Service Event | 否 | 可把 Warning Event 纳入，但需控制噪声 |
| LoadBalancer 地址未分配 | `ServiceLoadBalancerPending` | 已覆盖 | Service status | 部分 | ZKE 独有 |

### 5.5 Ingress

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| 未指定 IngressClass | 无 | 可复用 | IngressClassName + IngressClass 列表 | 否 | Ingress 在缓存中，IngressClass 不在 |
| IngressClass 不存在 | 无 | 可复用 | IngressClass 读取 | 否 | |
| 默认后端 Service 不存在 | `IngressBackendServiceNotFound` | 已覆盖 | Service 列表 | 否 | |
| 规则后端 Service 不存在 | 同 finding | 已覆盖 | Service 列表 | 否 | |
| 后端端口 / 端点缺失 | `IngressBackendPortNotFound`、`NoEndpoints`、`NoReadyEndpoints` | 已覆盖（更强） | Service + EndpointSlice | 否 | K8sGPT 不检查 |
| TLS Secret 不存在 | 无 | 不适用 | Secret | 不缓存 | Secret 边界；控制器 `Rejected`/`ConfigurationError` Event 已由 ZKE 覆盖 |
| 地址未分配 / 控制器拒绝 | `IngressAddressPending`、`IngressControllerRejected` | 已覆盖 | Ingress status + Event | 否 | ZKE 独有 |

### 5.6 Gateway API

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| GatewayClass `Accepted` 非 True | 无 | 需新增 | GatewayClass status | 否 | 需要新的 typed family 与入口 |
| Gateway 的 GatewayClass 不存在 | 无 | 可复用 | GatewayClassName + GatewayClass | 否 | |
| Gateway `Accepted`/`Programmed` 非 True | `GatewayNotAccepted`、`GatewayNotProgrammed`、`GatewayNotReady` | 已覆盖（更强） | Gateway Conditions | 否 | ZKE 还报地址、Listener |
| Gateway 地址/Listener 冲突 | `GatewayAddressPending`、`GatewayListenerConflicted` 等 | 已覆盖（ZKE 独有） | Gateway status | 否 | |
| HTTPRoute 的 Gateway 不存在 / 未接受 | `GatewayRouteUnattached`、`GatewayRouteNotAccepted` | 已覆盖 | Route parent Conditions | 否 | |
| HTTPRoute 后端 Service / 端口不存在 | `GatewayRouteReferencesInvalid` | 已覆盖（控制器权威） | Route parent Conditions | 否 | ZKE 依赖控制器的 `ResolvedRefs`，不跨 Namespace 自行跟随 |
| HTTPRoute `allowedRoutes` 命名空间不匹配 | `GatewayRouteNotAccepted` | 已覆盖 | Route Conditions | 否 | 不自行计算，避免与控制器结论冲突 |

### 5.7 Autoscaling

#### HPA

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| `ScalingLimited=True`（排除最小副本下的 `TooFewReplicas`） | `HPAScalingLimited` | 已覆盖（需补抑制） | HPA Conditions + Min/DesiredReplicas | 部分 | ZKE 当前会误报最小副本场景 |
| 其他 Condition 为 False | `HPAUnableToScale`、`HPAMetricsUnavailable` | 已覆盖（部分） | HPA Conditions | 部分 | 未知 Condition 类型被忽略 |
| scaleTargetRef Kind 不支持 | 无 | 可复用 | HPA target | 否 | ZKE 静默跳过 |
| scaleTargetRef 目标不存在 | 仅 degraded，无 finding | 可复用 | 目标读取 | 否 | 应补 finding |
| 使用利用率指标但目标容器无 requests | 无 | 可复用 | WorkloadContainerTemplate.Resources | 否 | |
| status.observedGeneration 陈旧 | `HPAStatusStale` | 已覆盖（ZKE 独有） | generation | 否 | |

#### VPA / KEDA

K8sGPT 0.4.36 与 main 都没有 VPA/KEDA Analyzer。ZKE 已有 `VPAStatusStale`、
`VPARecommendationUnavailable`、`VPAConfigurationUnsupported`、`VPANoPodsMatched`、`VPALowConfidence`、
`KEDANotReady`、`KEDAFallbackActive`，属于 ZKE 独有能力，无需对照补缺。

### 5.8 Policy

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| PDB `DisruptionAllowed=False` | `PDBNoDisruptionsAllowed` | 已覆盖 | PDB Conditions | 部分 | ZKE 不跳过 null selector，需确认是否误报 |
| NetworkPolicy 空选择器且允许全部流量 | 无 | 不适用 | NP spec + Pod 列表 | 部分 | 静态配置审计，不是状态故障 |
| NetworkPolicy 未匹配任何 Pod | 无 | 不适用 | NP selector + Pod 列表 | 部分 | 同上；如产品要做独立审计再新增 |

### 5.9 Storage

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| 多个默认 StorageClass | 无 | 需新增 | StorageClass 列表 + 默认类注解 | 否 | 缓存的裁剪对象删除了 annotations，必须实时读 |
| PV `Released` / `Failed` | 无 | 需新增（入口） | PV status | 部分 | 需要集群级 PV describe 入口 |
| PV/PVC 容量小于 1Gi | 无 | 不适用 | capacity | — | 启发式，不是故障 |
| PVC `Pending` | `PVCPending` | 已覆盖（更强） | PVC phase + Event/Condition | 部分 | 缓存摘要只有 phase，无 reason/Event |
| PVC `Lost` | 无 | 可复用 | PVC phase | 部分 | |
| PVC 无 StorageClass 且无 volumeName | 无 | 可复用 | PVC summary | 部分 | |

### 5.10 ConfigMap

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| 未被任何 Pod 引用 | 无 | 可复用 | ConfigMap 列表 + Pod spec 引用 | 不缓存 | 需实时读；ConfigMap 已在 Server 配置读写能力内 |
| 空 ConfigMap | 无 | 可复用 | ConfigMap data | 不缓存 | |
| 大于 1MB | 无 | 可复用 | ConfigMap data 大小 | 不缓存 | |
| 排除 `kube-root-ca.crt` / sidecar 模式 | — | — | — | — | 0.4.36 缺此排除，实测误报；main 已修 |

注意：ConfigMap 当前在 ZKE 的产品边界里属于“无类型化入口”。补这些规则等于把 describe 扩展成
配置审计，需要产品确认，而不是单纯补代码。

### 5.11 Security / RBAC

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| default ServiceAccount 被 Pod 使用 | 无 | 可复用 | PodDetail.ServiceAccountName | 否 | 实测在 `zke-system` 可命中 |
| RoleBinding 引用的 Role/ClusterRole 含 `*` | 无 | 可复用 | Role/ClusterRole rules | 不缓存 | 复用 `authorization.go` 的读取能力 |
| Pod 使用 privileged 容器 | 无 | 需新增（数据） | Pod securityContext | 不缓存 | PodDetail 未暴露 securityContext；工作负载模板有 `Privileged` |
| Pod 未定义 securityContext | 无 | 需新增（数据） | Pod securityContext | 不缓存 | 同上 |

RBAC 对象在 ZKE 中由独立权限与专用接口隔离；把 RBAC 读取接进 describe 需要同时确认权限边界。

### 5.12 Admission Webhook

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| Webhook 指向的 Service 不存在 | 无 | 可复用 | Webhook 配置 + Service | 不缓存 | 集群级 GET；不需要 Event |
| Service 无 active Pod | 无 | 可复用 | Webhook + Service selector + Pod 列表 | 不缓存 | |
| Webhook 指向非 Running 接收 Pod | 无 | 可复用 | 同上 | 不缓存 | |

Validating/Mutating WebhookConfiguration 是集群级对象，ZKE 通用 describe 会返回
`unsupported_scope`，但上述规则不依赖 Event，可直接增加 typed family。

### 5.13 ValidatingAdmissionPolicy

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| CEL type-check warning | 无 | 需新增 | VAP `status.typeChecking` | 不缓存 | 仅 K8sGPT main，0.4.36 无 |
| Binding 引用不存在的 Policy | 无 | 需新增 | VAPBinding | 不缓存 | 同上 |

### 5.14 DRA ResourceClaim

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| ResourceClaim 引用不存在的 DeviceClass | 无 | 需新增 | `resource.k8s.io/v1beta1` ResourceClaim + DeviceClass | 不缓存 | 仅 main；需要 Agent discovery/RBAC 与新的资源家族 |

### 5.15 Karpenter

| K8sGPT 规则 | ZKE 对应 | 判定 | 所需数据 | 缓存 | 说明 |
| --- | --- | --- | --- | --- | --- |
| NodeClaim `Launched/Registered/Initialized=False` | 无 | 需新增 | `karpenter.sh/v1` NodeClaim | 不缓存 | 仅 main；集群级 |
| NodePool `Ready=False` 或达到 `spec.limits` | 无 | 需新增 | `karpenter.sh/v1` NodePool | 不缓存 | 仅 main；集群级 |

### 5.16 Log 与 OLM

| K8sGPT 规则 | ZKE 对应 | 判定 | 说明 |
| --- | --- | --- | --- |
| Pod 日志错误行扫描 | 无 | 不适用 | 日志正文属于独立日志能力，describe 只读状态 |
| OLM：ClusterCatalog、ClusterServiceVersion、Subscription、InstallPlan、CatalogSource、OperatorGroup、ClusterExtension | 无 | 不适用 | ZKE 没有 OLM 集成，且这些 Analyzer 在 0.4.36 中默认未启用 |

## 6. 建议优先级

### P0：修正现有规则的错误与缺口

1. HPA `ScalingLimited=True` 在最小副本下的 `TooFewReplicas` 抑制，避免把副本下限当成故障。
2. HPA scaleTargetRef 不存在或 Kind 不支持时给出 finding，而不是只记 degraded。
3. 确认 PDB null selector 是否应跳过，避免对不可能阻塞驱逐的 PDB 报警。

### P1：复用现有读取即可落地的高价值审计

1. Security：default ServiceAccount 使用、RoleBinding 通配符权限。
2. Webhook：Service 不存在、无 active 接收 Pod。
3. ConfigMap：未使用、空、超大；需先确认是否纳入 describe 还是独立的资源审计。
4. Storage：多个默认 StorageClass、PV Released/Failed；需要先设计集群级入口。
5. Pod：Evicted；探针杀死归因；`FailedCreatePodSandBox`；补全 waiting 错误原因。
6. Node：EKS/AKS/node-problem-detector 扩展 Condition 的已知健康映射。

### P2：工作负载细节与数据字段补齐

1. StatefulSet `serviceName` 指向的 Service 是否存在。
2. StatefulSet volumeClaimTemplate 的 StorageClass 是否存在（需补原始 spec 读取）。
3. DaemonSet 就绪数小于期望数。
4. Job/CronJob suspend；CronJob 负 `startingDeadlineSeconds`。
5. Job `Status.Failed>0` 且无 Failed Condition 的分支。
6. Pod securityContext / privileged（需扩展 PodDetail）。

### P3：CRD 与新资源家族

1. ValidatingAdmissionPolicy 与 Binding。
2. DRA ResourceClaim / DeviceClass。
3. Karpenter NodeClaim / NodePool。

这些只在 K8sGPT main 中存在，已安装的 0.4.36 也没有；优先级应低于已启用 Analyzer 的缺口。

## 7. 与现有产品边界的关系

`docs/features/container-service.md` 已明确：

- ConfigMap、LimitRange、NetworkPolicy：无类型化入口；理由是“没有可可靠解释为对象故障的 status”。
- Secret：无诊断入口，不能为事件便利放宽读取边界。
- PV、StorageClass、Namespace 等集群级对象：无类型化入口，集群级 Event 归属不确定。
- Role、RoleBinding、ClusterRole、ClusterRoleBinding：无诊断入口，由独立 RBAC 权限与专用接口隔离。

因此本文标为“可复用”的 ConfigMap/Security/Webhook/Storage 规则，落地前都需要先确认是否改变上述产品边界。
如果确认只做“引用完整性检查”而不引入新的敏感数据读取，可以在 `kubernetesdescribe` 增加新 family；
否则应作为独立的资源审计能力，而不是塞进 describe。

## 8. 验证与未验证

已验证：

- `go test ./pkg/server/kubernetesdescribe/...` 通过。
- 在 `orbstack` 上执行 K8sGPT 0.4.36 的默认与扩展 Analyzer 对跑，确认：
  - 0.4.36 的 `kube-root-ca.crt` ConfigMap 误报；
  - Security/ServiceAccount 规则可在真实集群命中；
  - `ResourceClaim`、`NodeClaim`、`NodePool`、`ValidatingAdmissionPolicy` 不在 0.4.36 的 Analyzer 列表中。

未验证：

- 未使用 ZKE describe 对同一集群做在线逐条对跑（缺少管理员会话）。本文的 ZKE 侧结论来自源码与单测；
  补规则后应补充一次带认证的在线对跑。
- 未在启用 DRA 或 Karpenter 的集群上验证对应 CRD 规则；当前测试集群没有这些 CRD。
